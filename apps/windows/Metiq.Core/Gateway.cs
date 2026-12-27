using System.Collections.Concurrent;
using System.Diagnostics;
using System.Net;
using System.Net.Security;
using System.Net.WebSockets;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Threading.Channels;
using Json.Schema;
using Metiq.App.Gateway;

namespace Metiq;

public sealed class GatewayException(string code) : Exception(code)
{
    public string Code { get; } = code;
    internal bool IsRpcRejection { get; init; }
    internal string? RemoteMessage { get; init; }
    internal JsonElement? RemoteDetails { get; init; }
    public bool IsPermissionDenial { get; internal init; }
    public bool RequiresDeviceAuthorization => RemoteDetails is { } details && details.String("code") == "CONTROL_ADMIN_ACL_REQUIRED";
}

public readonly record struct GatewayEvent(string Name, JsonElement Payload);
public interface IOperatorConnection : IAsyncDisposable
{
    ManagementGrant? ManagementGrant => null;
    bool Allows(string method);
    bool SupportsEvent(string name);
    bool HistoryDelta => false;
    int MaxPayload => 0;
    string? PairedDeviceId => null;
    bool AllowsConnectionFeature(string feature) => false;
    Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel);
    Task SubscribeAsync(string[] events, CancellationToken cancel);
    ChannelReader<GatewayEvent> Events { get; }
    Task<string> Completion { get; }
}

public sealed class Gateway : IOperatorConnection
{
    private const int Limit = 16 * 1024 * 1024;
    private const int MaxRequests = 64;
    private readonly WebSocket socket;
    private readonly IDisposable? handler;
    private readonly CancellationTokenSource lifetime = new();
    private readonly SemaphoreSlim writer = new(1);
    private readonly object gate = new();
    private readonly Dictionary<string, TaskCompletionSource<JsonElement>?> pending = new();
    private readonly Channel<GatewayEvent> events;
    private readonly TaskCompletionSource<string> completion = new(TaskCreationOptions.RunContinuationsAsynchronously);
    private readonly HashSet<string> methods, advertisedEvents, scopes;
    private readonly ConcurrentDictionary<string, byte> subscribed = new();
    private readonly int maxPayload;
    private readonly Task reader;
    private Task? close;
    private static readonly string Definitions = LoadDefinitions();
    private static string LoadDefinitions()
    {
        using var stream = typeof(Gateway).Assembly.GetManifestResourceStream("Metiq.Core.gateway.schema.json")!;
        using var doc = JsonDocument.Parse(stream);
        var defs = doc.RootElement.GetProperty("$defs").EnumerateObject()
            .ToDictionary(p => p.Name, p => p.Value.GetRawText());
        foreach (var (name, schema) in DesktopContract.SchemaDefs) defs[name] = schema;
        return JsonSerializer.SerializeToElement(defs.ToDictionary(p => p.Key, p => JsonNode.Parse(p.Value))).GetRawText();
    }
    private static readonly ConcurrentDictionary<string, JsonSchema> Schemas = new();

    public ManagementGrant ManagementGrant { get; }
    public string Role { get; }
    public string? PairedDeviceId { get; }
    private readonly string? serverVersion;
    public int Protocol { get; }
    public IReadOnlyList<string> Scopes { get; }
    public bool HistoryDelta { get; }
    public int MaxPayload => maxPayload;
    internal string? IssuedToken { get; }
    public ChannelReader<GatewayEvent> Events => events.Reader;
    public Task<string> Completion => completion.Task;

    private Gateway(WebSocket socket, IDisposable? handler, JsonElement hello, int buffer, string? pairedDeviceId)
    {
        this.socket = socket;
        PairedDeviceId = pairedDeviceId;
        this.handler = handler;
        serverVersion = hello.At("server").String("version");
        Protocol = hello.GetProperty("protocol").GetInt32();
        var features = hello.GetProperty("features");
        methods = features.At("methods").Strings().ToHashSet(StringComparer.Ordinal);
        advertisedEvents = features.At("events").Strings().ToHashSet(StringComparer.Ordinal);
        HistoryDelta = features.At("chatHistoryDelta").ValueKind == JsonValueKind.True;
        var auth = hello.GetProperty("auth");
        Role = auth.String("role") ?? throw new GatewayException("auth");
        var granted = auth.At("scopes");
        Scopes = Array.AsReadOnly(granted.ValueKind == JsonValueKind.Null && Role == "node" ? [] : granted.Strings());
        scopes = Scopes.ToHashSet(StringComparer.Ordinal);
        ManagementGrant = new(hello.At("server").String("version"), Role, Scopes,
                              Array.AsReadOnly(methods.ToArray()));
        IssuedToken = auth.String("deviceToken");
        var bound = hello.At("policy").At("maxPayload");
        maxPayload = bound.ValueKind == JsonValueKind.Undefined ? Limit : Math.Clamp(bound.GetInt32(), 1, Limit);
        events = Channel.CreateBounded<GatewayEvent>(new BoundedChannelOptions(buffer) { SingleWriter = true });
        reader = ReadLoopAsync();
    }

    public static Task<Gateway> DialAsync(NativeProfile profile, IDeviceVault vault, CancellationToken cancel) =>
        DialNetworkAsync(profile, () =>
        {
            var value = vault.Read(profile, "operator") ?? throw new GatewayException("unpaired");
            try { return (new DeviceIdentity(value.Seed), "deviceToken", value.Token); }
            finally { System.Security.Cryptography.CryptographicOperations.ZeroMemory(value.Seed); }
        }, cancel, scopes: []); // Use the grants approved for this paired token.

    internal static async Task<Gateway> DialNetworkAsync(NativeProfile profile,
        Func<(DeviceIdentity Identity, string Field, string Secret)> credentials, CancellationToken cancel, string[]? scopes = null)
    {
        var uri = profile.GatewayUri();
        var socket = new ClientWebSocket();
        socket.Options.CollectHttpResponseDetails = true;
        bool badCertificate = false;
        var http = new HttpMessageInvoker(new SocketsHttpHandler
        {
            AllowAutoRedirect = false,
            UseProxy = false,
            UseCookies = false,
            // Observe the default system chain/name decision; never override rejection.
            SslOptions = new SslClientAuthenticationOptions
            {
                RemoteCertificateValidationCallback = (_, _, _, errors) =>
                {
                    badCertificate = errors != SslPolicyErrors.None;
                    return !badCertificate;
                }
            }
        });
        try
        {
            await socket.ConnectAsync(uri, http, cancel).ConfigureAwait(false);
            return await HandshakeAsync(socket, http, credentials, cancel, scopes: scopes).ConfigureAwait(false);
        }
        catch (Exception e)
        {
            socket.Dispose();
            http.Dispose();
            if (badCertificate || e.InnerException is HttpRequestException { HttpRequestError: HttpRequestError.SecureConnectionError } ||
                e is WebSocketException && socket.HttpStatusCode is >= HttpStatusCode.MultipleChoices and < HttpStatusCode.BadRequest)
                throw new GatewayException("trust");
            // A trusted reverse proxy can briefly answer while its daemon is
            // restarting. Keep the bound endpoint and let the existing backoff
            // reconnect; never treat redirects or other HTTP failures as temporary.
            if (e is WebSocketException && socket.HttpStatusCode is
                HttpStatusCode.BadGateway or HttpStatusCode.ServiceUnavailable or HttpStatusCode.GatewayTimeout)
                throw new GatewayException("transport");
            if (e is WebSocketException && socket.HttpStatusCode != 0)
                throw new GatewayException("protocol");
            throw;
        }
    }

    internal static async Task<Gateway> HandshakeAsync(WebSocket socket, IDisposable? handler,
        Func<(DeviceIdentity Identity, string Field, string Secret)> credentials, CancellationToken cancel,
        string role = "operator", string[]? scopes = null, int min = DesktopContract.ProtocolVersion,
        int max = DesktopContract.ProtocolVersion, int buffer = 32)
    {
        try
        {
            var challenge = await ReceiveAsync(socket, cancel).ConfigureAwait(false);
            if (challenge.String("type") != "event" || challenge.String("event") != "connect.challenge" ||
                challenge.At("payload").String("nonce") is not { Length: > 0 } nonce ||
                !challenge.At("payload").GetProperty("ts").TryGetInt64(out _))
                throw new GatewayException("protocol");
            var (identity, field, secret) = credentials();
            var connect = identity.Connect(nonce, role, scopes ?? ["operator.read", "operator.write", "operator.approvals"],
                field, secret, min, max);
            var request = Request("connect", "connect", JsonSerializer.SerializeToElement(connect));
            await socket.SendAsync(request.AsMemory(), WebSocketMessageType.Text, true, cancel).ConfigureAwait(false);
            var frame = await ReceiveAsync(socket, cancel).ConfigureAwait(false);
            if (frame.String("id") != "connect" || frame.String("type") != "res") throw new GatewayException("protocol");
            var hello = Response(frame);
            if (hello.String("type") != "hello-ok" || hello.At("server").String("connId") is not { Length: > 0 } ||
                hello.GetProperty("protocol").GetInt32() < min || hello.GetProperty("protocol").GetInt32() > max)
                throw new GatewayException("protocol");
            if (hello.At("auth").String("role") != role) throw new GatewayException("auth");
            return new Gateway(socket, handler, hello, buffer, field == "deviceToken" ? identity.Id : null);
        }
        catch (Exception e) when (e is KeyNotFoundException or JsonException or InvalidOperationException or FormatException)
        { throw new GatewayException("protocol"); }
    }

    public bool SupportsEvent(string name) => advertisedEvents.Contains(name);
    public bool AllowsConnectionFeature(string feature) =>
        ConnectionActions.Allows(feature, serverVersion, Role, Allows, SupportsEvent, HasScope);

    private bool HasScope(string scope) => scopes.Contains(scope) || scopes.Contains("operator.admin") ||
        scope == "operator.read" && scopes.Contains("operator.write");

    private static readonly Dictionary<string, string> NodeRequests = new()
    {
        ["node.pending.pull"] = "NodePull", ["node.pending.ack"] = "NodeAck",
        ["node.invoke.progress"] = "NodeProgress", ["node.invoke.result"] = "NodeResult",
        ["node.artifact.upload"] = "NodeArtifactUpload"
    };

    private static readonly Dictionary<string, (string Scope, string Definition)> ExtraOperatorRequests = new()
    {
        ["node.invoke"] = ("operator.admin", "NodeInvoke"), ["node.invoke.cancel"] = ("operator.admin", "NodeInvocationRef"),
        ["transcripts.list"] = ("operator.read", "TranscriptsList"), ["transcripts.get"] = ("operator.read", "TranscriptsGet"),
        ["transcripts.status"] = ("operator.read", "TranscriptsStatus"), ["transcripts.export"] = ("operator.read", "TranscriptsExport")
    };

    public bool Allows(string method) => methods.Contains(method) && (Role == "node"
        ? NodeRequests.ContainsKey(method) || method == "events.subscribe"
        : (DesktopContract.Methods.TryGetValue(method, out var rule)
          ? method == "events.subscribe" || rule.Scope is null || HasScope(rule.Scope)
          : ExtraOperatorRequests.TryGetValue(method, out var extra) && HasScope(extra.Scope)));

    internal static bool Valid(string definition, JsonElement value) => Schemas.GetOrAdd(definition, name =>
        JsonSchema.FromText("{\"$defs\":" + Definitions + ",\"$ref\":\"#/$defs/" + name + "\"}"))
        .Evaluate(JsonNode.Parse(value.GetRawText())).IsValid;

    public async Task SubscribeAsync(string[] names, CancellationToken cancel)
    {
        if (names.Any(name => !SupportsEvent(name) || Role == "node" && name is not ("node.invoke.request" or "node.invoke.cancel")))
            throw new GatewayException("unsupported");
        foreach (var name in names) subscribed.TryAdd(name, 0);
        try
        {
            var result = await CallAsync("events.subscribe", new { events = names }, cancel).ConfigureAwait(false);
            if (!names.All(result.At("events").Strings().Contains)) throw new GatewayException("protocol");
        }
        catch
        {
            foreach (var name in names) subscribed.TryRemove(name, out _);
            throw;
        }
    }

    public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel) =>
        CallFrameAsync(method, parameters is JsonElement element ? element :
            parameters is null ? default : JsonSerializer.SerializeToElement(parameters), null, cancel);

    internal async Task<JsonElement> CallFrameAsync(string method, JsonElement parameters, byte[]? binary, CancellationToken cancel)
    {
        if (Completion.IsCompleted) throw new GatewayException("closed");
        if (!Allows(method)) throw new GatewayException(methods.Contains(method) ? "denied" : "unsupported");
        var definition = Role == "node" ? NodeRequests.GetValueOrDefault(method) : ExtraOperatorRequests.GetValueOrDefault(method).Definition;
        if (DesktopContract.Methods.TryGetValue(method, out var rule))
        {
            if (rule.ParamsRequired && parameters.ValueKind == JsonValueKind.Undefined) throw new GatewayException("params");
            definition ??= rule.RequestDef;
        }
        if (definition is not null && parameters.ValueKind != JsonValueKind.Undefined && !Valid(definition, parameters))
            throw new GatewayException("params");

        var id = Guid.NewGuid().ToString("N");
        var data = Request(id, method, parameters);
        if (binary is not null)
        {
            if (Role != "node" || method != "node.artifact.upload" || data.Length > 4096 || binary.Length is 0 or > 524288)
                throw new GatewayException("params");
            data = [..data, 10, ..binary];
        }
        if (data.Length > maxPayload) throw new GatewayException("write-limit");

        var waiter = new TaskCompletionSource<JsonElement>(TaskCreationOptions.RunContinuationsAsynchronously);
        bool attempted = false;
        using var linked = CancellationTokenSource.CreateLinkedTokenSource(cancel, lifetime.Token);
        try { await writer.WaitAsync(linked.Token).ConfigureAwait(false); }
        catch (OperationCanceledException) when (!cancel.IsCancellationRequested)
        { throw new GatewayException("closed"); }
        try
        {
            lock (gate)
            {
                if (completion.Task.IsCompleted || close is not null) throw new GatewayException("closed");
                if (pending.Count >= MaxRequests) throw new GatewayException("busy");
                pending.Add(id, waiter);
            }
            attempted = true;
            await socket.SendAsync(data.AsMemory(), binary is null ? WebSocketMessageType.Text : WebSocketMessageType.Binary,
                true, lifetime.Token).ConfigureAwait(false);
        }
        catch (Exception) when (attempted)
        {
            Finish("transport");
            throw new GatewayException("indeterminate");
        }
        finally { writer.Release(); }

        try { return await waiter.Task.WaitAsync(cancel).ConfigureAwait(false); }
        catch (OperationCanceledException)
        {
            lock (gate)
                if (pending.ContainsKey(id)) pending[id] = null; // Retire only on wire response or close.
            throw;
        }
    }

    private async Task ReadLoopAsync()
    {
        var reason = "closed";
        try
        {
            while (!lifetime.IsCancellationRequested)
            {
                var frame = await ReceiveAsync(socket, lifetime.Token).ConfigureAwait(false);
                switch (frame.String("type"))
                {
                    case "res":
                        var id = frame.String("id") ?? throw new GatewayException("protocol");
                        TaskCompletionSource<JsonElement>? waiter;
                        lock (gate)
                            if (!pending.Remove(id, out waiter)) throw new GatewayException("protocol");
                        try { waiter?.TrySetResult(Response(frame)); if (waiter is null) _ = Response(frame); }
                        catch (GatewayException e)
                        {
                            waiter?.TrySetException(e);
                            if (e.Code == "protocol") throw;
                        }
                        break;
                    case "event":
                        var name = frame.String("event") ?? throw new GatewayException("protocol");
                        if (subscribed.ContainsKey(name) && !events.Writer.TryWrite(new(name, frame.At("payload"))))
                            throw new GatewayException("overflow");
                        break;
                    default: throw new GatewayException("protocol");
                }
            }
        }
        catch (GatewayException e)
        {
            reason = e.Code;
            if (reason == "closed" && socket.State == WebSocketState.CloseReceived)
            {
                using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(3));
                try
                {
                    await writer.WaitAsync(deadline.Token).ConfigureAwait(false);
                    try { await socket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "", deadline.Token).ConfigureAwait(false); }
                    finally { writer.Release(); }
                }
                catch (Exception closeError) when (closeError is OperationCanceledException or WebSocketException)
                { reason = "transport"; }
            }
        }
        catch (WebSocketException) { reason = "transport"; }
        catch (OperationCanceledException) { }
        catch (Exception e) when (e is JsonException or InvalidOperationException) { reason = "protocol"; }
        finally { Finish(reason); }
    }

    private void Finish(string reason)
    {
        lock (gate)
        {
            if (completion.Task.IsCompleted) return;
            completion.TrySetResult(reason);
            foreach (var waiter in pending.Values) waiter?.TrySetException(new GatewayException("indeterminate"));
            pending.Clear();
        }
        events.Writer.TryComplete();
        lifetime.Cancel();
        if (reason != "closed") socket.Abort();
    }

    public ValueTask DisposeAsync()
    {
        lock (gate) return new ValueTask(close ??= CloseAsync());
    }

    private async Task CloseAsync()
    {
        // Leave the reader in sole possession of ReceiveAsync. Send close output,
        // then wait for its peer acknowledgement (deadline is failure, not success).
        try
        {
            using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(3));
            await writer.WaitAsync(deadline.Token).ConfigureAwait(false);
            try
            {
                if (socket.State is WebSocketState.Open or WebSocketState.CloseReceived)
                    await socket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "", deadline.Token).ConfigureAwait(false);
            }
            finally { writer.Release(); }
            await reader.WaitAsync(deadline.Token).ConfigureAwait(false);
        }
        catch (Exception e) when (e is OperationCanceledException or WebSocketException)
        {
            Finish("close-unconfirmed");
            socket.Abort();
            await reader.ConfigureAwait(false);
            throw new GatewayException("close-unconfirmed");
        }
        finally
        {
            Finish("closed");
            socket.Dispose();
            handler?.Dispose();
        }
    }

    internal static byte[] Request(string id, string method, JsonElement parameters) =>
        parameters.ValueKind == JsonValueKind.Undefined
            ? JsonSerializer.SerializeToUtf8Bytes(new { type = "req", id, method })
            : JsonSerializer.SerializeToUtf8Bytes(new { type = "req", id, method, @params = parameters });

    private static JsonElement Response(JsonElement frame)
    {
        var ok = frame.At("ok").ValueKind;
        var error = frame.At("error");
        var payload = frame.At("payload");
        if (ok == JsonValueKind.True && error.ValueKind == JsonValueKind.Undefined) return payload;
        if (ok == JsonValueKind.False && payload.ValueKind == JsonValueKind.Undefined &&
            error.String("code") is { Length: > 0 } code) throw new GatewayException(code)
            {
                IsRpcRejection = true,
                RemoteMessage = error.String("message"),
                RemoteDetails = error.At("details"),
                IsPermissionDenial = code is "NOT_LINKED" or "NOT_PAIRED" ||
                    error.At("details").String("code") is "METHOD_SCOPE_REQUIRED" or "METHOD_ROLE_DENIED" or "OPERATOR_ROLE_DENIED"
            };
        throw new GatewayException("protocol");
    }

    private static readonly ChannelWriter<string>? GraphTrace = StartGraphTrace();
    internal static bool GraphTraceEnabled => GraphTrace is not null;
    internal static void TraceGraph(string line) => GraphTrace?.TryWrite(line);

    private static ChannelWriter<string>? StartGraphTrace()
    {
        if (Environment.GetEnvironmentVariable("METIQ_MEMORY_GRAPH_TRACE") != "1") return null;
        var diagnostics = Channel.CreateBounded<string>(new BoundedChannelOptions(32) { SingleReader = true });
        _ = Task.Run(async () =>
        {
            try
            {
                await foreach (var line in diagnostics.Reader.ReadAllAsync().ConfigureAwait(false))
                    await Console.Error.WriteLineAsync(line).ConfigureAwait(false);
            }
            catch (IOException) { diagnostics.Writer.TryComplete(); }
        });
        return diagnostics.Writer;
    }

    private static async Task<JsonElement> ReceiveAsync(WebSocket socket, CancellationToken cancel)
    {
        using var stream = new MemoryStream();
        var bytes = new byte[8192];
        ValueWebSocketReceiveResult result;
        var firstChunk = 0L;
        var chunks = 0;
        do
        {
            result = await socket.ReceiveAsync(bytes.AsMemory(), cancel).ConfigureAwait(false);
            if (GraphTrace is not null && chunks++ == 0) firstChunk = Stopwatch.GetTimestamp();
            if (result.MessageType == WebSocketMessageType.Close)
                throw new GatewayException("closed");
            if (result.MessageType != WebSocketMessageType.Text) throw new GatewayException("protocol");
            if (stream.Length + result.Count > Limit) throw new GatewayException("read-limit");
            stream.Write(bytes, 0, result.Count);
        } while (!result.EndOfMessage);
        var received = GraphTrace is not null ? Stopwatch.GetTimestamp() : 0;
        using var doc = JsonDocument.Parse(stream.GetBuffer().AsMemory(0, checked((int)stream.Length)));
        var frame = doc.RootElement.Clone();
        if (GraphTrace is { } trace)
        {
            var decode = Stopwatch.GetElapsedTime(received);
            if (frame.ValueKind == JsonValueKind.Object && frame.TryGetProperty("payload", out var payload) &&
                payload.ValueKind == JsonValueKind.Object && payload.TryGetProperty("nodes", out _) && payload.TryGetProperty("edges", out _))
                trace.TryWrite(FormattableString.Invariant($"memory_graph_client bytes={stream.Length} chunks={chunks} receive_ms={Stopwatch.GetElapsedTime(firstChunk, received).TotalMilliseconds:F3} decode_ms={decode.TotalMilliseconds:F3}"));
        }
        return frame;
    }
}
