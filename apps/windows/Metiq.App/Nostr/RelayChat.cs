using System.Net;
using System.Net.Http.Headers;
using System.Net.WebSockets;
using System.Text.Json;

namespace Metiq.App.Nostr;

internal sealed record ChatUpdate(string Kind, string? Message = null, bool? Accepted = null, string? Reason = null,
    JsonElement? Detail = null, ChatRun? Run = null);

// A private relay connection, not a gateway transport. Own the WebSocket here
// so an old socket's AUTH acceptance can never authorize a refired REQ.
internal sealed class RelayChat : IAsyncDisposable
{
    private const int ReceiveLimit = 256 * 1024;
    private readonly CancellationTokenSource lifetime = new();
    private readonly SemaphoreSlim sends = new(1), signerCalls = new(1), turn = new(1);
    private readonly object gate = new();
    private readonly Func<int, long, string[][], string, JsonElement> sign;
    private readonly Func<string, string, JsonElement> wrap;
    private readonly Func<string, string, string> decrypt;
    private readonly Action retireSigner;
    private readonly Action<ChatUpdate> update;
    private readonly string author, daemon, session;
    private readonly Uri[] relays;
    private readonly Dictionary<string, ChatRun?> turns = new(StringComparer.Ordinal);
    private readonly Dictionary<string, string> pending = new(StringComparer.Ordinal);
    private readonly RecentIds outerSeen = new(), rumorSeen = new();
    private readonly Task worker;
    private Connection? active;
    private bool stopped;

    private sealed class Connection(int limit) : IDisposable
    {
        internal readonly ClientWebSocket Socket = new();
        internal readonly HttpMessageInvoker Dialer = new(new SocketsHttpHandler { AllowAutoRedirect = false, UseProxy = false, UseCookies = false });
        internal readonly int Limit = limit;
        internal string? Subscription;
        internal bool Ready, Live;
        public void Dispose() { Socket.Dispose(); Dialer.Dispose(); }
    }

    private sealed class RecentIds
    {
        private readonly HashSet<string> ids = new(StringComparer.Ordinal);
        private readonly Queue<string> order = new();
        internal bool Add(string id)
        {
            if (!ids.Add(id)) return false;
            order.Enqueue(id);
            if (order.Count > 4096) ids.Remove(order.Dequeue());
            return true;
        }
    }

    private sealed class PolicyFailure : IOException { }
    private sealed class Reconnect : IOException { }

    internal RelayChat(string author, string daemon, string session, Uri[] relays, Facade.Signer signer, Action<ChatUpdate> update, bool loopback = false)
        : this(author, daemon, session, relays,
            (kind, time, tags, text) => RelayChatWire.Sign(signer, author, kind, time, tags, text),
            (message, text) => RelayChatWire.Wrap(signer, author, daemon, session, message, text),
            (peer, cipher) => {
                var rc = Facade.RemoteDecrypt(signer, peer, cipher, out var plain);
                try
                {
                    Facade.Check(rc);
                    return System.Runtime.InteropServices.Marshal.PtrToStringUTF8(plain) ?? throw new InvalidDataException();
                }
                finally { Facade.FreeSecretString(plain); }
            }, signer.Dispose, update, loopback) { }

    internal RelayChat(string author, string daemon, string session, Uri[] relays,
        Func<int, long, string[][], string, JsonElement> sign, Func<string, string, JsonElement> wrap,
        Func<string, string, string> decrypt, Action retireSigner, Action<ChatUpdate> update, bool loopback)
    {
#if !METIQ_EXPERIMENTAL_RELAY_CHAT
        if (!loopback) throw new NotSupportedException("Experimental relay chat is not enabled.");
#endif
        if (!RelayChatWire.IsKey(author) || !RelayChatWire.IsKey(daemon) || !RelayChatWire.IsRef(session) ||
            relays.Length is < 1 or > 4 || relays.Distinct().Count() != relays.Length ||
            relays.Any(url => !url.IsAbsoluteUri || url.Scheme != (loopback ? "ws" : "wss") ||
                              loopback && !url.IsLoopback || url.UserInfo.Length != 0 || url.Query.Length != 0 || url.Fragment.Length != 0))
            throw new ArgumentException("Invalid relay chat configuration.");
        this.author = author; this.daemon = daemon; this.session = session; this.relays = relays;
        this.sign = sign; this.wrap = wrap; this.decrypt = decrypt; this.update = update; this.retireSigner = retireSigner;
        worker = Task.Run(() => RunAsync(lifetime.Token));
    }

    internal async Task<string> SendAsync(string text)
    {
        lock (gate)
        {
            if (stopped || !turn.Wait(0)) throw new InvalidOperationException("Relay chat is busy or stopped.");
        }
        try
        {
            var cancel = lifetime.Token;
            Connection conn;
            lock (gate)
            {
                conn = active ?? throw new InvalidOperationException("Relay chat is offline.");
                if (!conn.Ready || turns.Count >= 1024 || pending.Count >= 64) throw new InvalidOperationException("Relay chat is not ready.");
            }
            var message = Guid.NewGuid().ToString();
            var ev = await WithSigner(() => wrap(message, text), cancel);
            var id = ev.GetProperty("id").GetString()!;
            await sends.WaitAsync(cancel);
            try
            {
                lock (gate)
                {
                    if (active != conn || !conn.Ready || stopped) throw new InvalidOperationException("Relay chat changed connection.");
                    turns.Add(message, null);
                    pending.Add(id, message);
                }
                try { await SendFrame(conn, cancel, "EVENT", ev); }
                catch (Exception ex) when (ex is WebSocketException or IOException or ObjectDisposedException or InvalidOperationException)
                {
                    conn.Socket.Abort(); // Never replay an unconfirmed publication.
                }
            }
            finally { sends.Release(); }
            return message;
        }
        finally { turn.Release(); }
    }

    private async Task<T> WithSigner<T>(Func<T> action, CancellationToken cancel)
    {
        await signerCalls.WaitAsync(cancel);
        try { return await Task.Run(action, cancel); }
        finally { signerCalls.Release(); }
    }

    private static async Task<int> Eligible(Uri relay, CancellationToken cancel)
    {
        using var http = new HttpClient(new SocketsHttpHandler { AllowAutoRedirect = false, UseProxy = false, UseCookies = false })
            { Timeout = Timeout.InfiniteTimeSpan };
        using var deadline = CancellationTokenSource.CreateLinkedTokenSource(cancel);
        deadline.CancelAfter(TimeSpan.FromSeconds(15)); // Failure bound, not readiness.
        using var request = new HttpRequestMessage(HttpMethod.Get, new UriBuilder(relay) { Scheme = relay.Scheme == "wss" ? "https" : "http", Port = relay.Port }.Uri);
        request.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue("application/nostr+json"));
        using var reply = await http.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, deadline.Token);
        if (reply.StatusCode != HttpStatusCode.OK) return 0;
        using var stream = await reply.Content.ReadAsStreamAsync(deadline.Token);
        var bytes = new byte[65537];
        var length = await stream.ReadAtLeastAsync(bytes, bytes.Length, false, deadline.Token);
        if (length == bytes.Length) return 0;
        using var doc = JsonDocument.Parse(bytes.AsMemory(0, length));
        var nips = doc.RootElement.GetProperty("supported_nips").EnumerateArray().Select(n => n.GetInt32()).ToArray();
        var limits = doc.RootElement.GetProperty("limitation");
        if (!nips.Contains(42) || !nips.Contains(59) || !limits.GetProperty("auth_required").GetBoolean() ||
            limits.TryGetProperty("payment_required", out var paid) && paid.GetBoolean()) return 0;
        return limits.TryGetProperty("max_message_length", out var max) ? Math.Clamp(max.GetInt32(), 0, ReceiveLimit) : ReceiveLimit;
    }

    private async Task RunAsync(CancellationToken cancel)
    {
        (Uri Url, int Limit)? selected = null;
        var failures = 0;
        try
        {
            while (!cancel.IsCancellationRequested)
            {
                Connection? conn = null;
                try
                {
                    selected ??= await Discover(cancel);
                    conn = await Connect(selected.Value.Url, selected.Value.Limit, cancel);
                    lock (gate) active = conn;
                    await Listen(conn, cancel);
                    throw new Reconnect();
                }
                catch (PolicyFailure) { return; }
                catch (Exception ex) when (!cancel.IsCancellationRequested && ex is (WebSocketException or HttpRequestException or IOException or OperationCanceledException))
                {
                    failures = conn?.Live == true ? 1 : Math.Min(failures + 1, 7);
                }
                finally
                {
                    string[] unknown;
                    lock (gate)
                    {
                        active = null;
                        unknown = [.. pending.Values];
                        pending.Clear();
                    }
                    if (conn is not null) await Retire(conn);
                    foreach (var id in unknown) update(new("publication", id, false, "Delivery unconfirmed"));
                }
                update(new("disconnected"));
                await Task.Delay(250 * (1 << (failures - 1)), cancel); // Transport backoff only.
            }
        }
        catch (Exception) when (cancel.IsCancellationRequested) { }
        catch (Exception ex) when (ex is InvalidOperationException or InvalidDataException or JsonException or ArgumentException or DllNotFoundException or EntryPointNotFoundException or BadImageFormatException or NotSupportedException)
        {
            update(new("unavailable"));
        }
        finally { update(new("stopped")); }
    }

    private async Task<(Uri, int)> Discover(CancellationToken cancel)
    {
        var eligible = new List<(Uri Url, int Limit)>();
        JsonElement? latest = null;
        bool interrupted = false;
        foreach (var url in relays)
        {
            cancel.ThrowIfCancellationRequested();
            int limit;
            try { limit = await Eligible(url, cancel); }
            catch (Exception ex) when (!cancel.IsCancellationRequested && ex is (HttpRequestException or IOException or OperationCanceledException))
            {
                interrupted = true;
                continue;
            }
            catch (Exception ex) when (ex is JsonException or InvalidOperationException or KeyNotFoundException or FormatException) { continue; }
            if (limit <= 0) continue;
            eligible.Add((url, limit));
            try
            {
                if (await ReadRelayList(url, limit, cancel) is { } candidateList && Newer(candidateList, latest)) latest = candidateList;
            }
            catch (PolicyFailure) { }
            catch (Exception ex) when (!cancel.IsCancellationRequested && ex is (WebSocketException or IOException or OperationCanceledException))
            {
                interrupted = true;
            }
        }
        if (latest is { } list)
            foreach (var candidate in eligible)
                if (list.GetProperty("tags").EnumerateArray().Any(tag => tag.GetArrayLength() is 2 or 3 &&
                    tag[0].GetString() == "r" && tag[1].GetString() == candidate.Url.AbsoluteUri &&
                    (tag.GetArrayLength() == 2 || tag[2].GetString() == "read"))) return candidate;
        if (interrupted) throw new Reconnect();
        throw new PolicyFailure();
    }

    private async Task<JsonElement?> ReadRelayList(Uri url, int limit, CancellationToken cancel)
    {
        var conn = await Connect(url, limit, cancel);
        JsonElement? latest = null;
        try
        {
            using var deadline = CancellationTokenSource.CreateLinkedTokenSource(cancel);
            deadline.CancelAfter(TimeSpan.FromSeconds(15));
            var id = await Subscribe(conn, new { kinds = new[] { 10002 }, authors = new[] { daemon }, limit = 1 }, deadline.Token);
            while (true)
            {
                var frame = await Next(conn, deadline.Token);
                if (Type(frame) == "AUTH") throw new Reconnect();
                if (Reference(frame) != id) continue;
                if (Type(frame) == "EOSE") return latest;
                if (Type(frame) == "CLOSED") Closed(conn, frame);
                if (Type(frame) == "EVENT" && frame.GetArrayLength() == 3 && IsList(frame[2]) && Newer(frame[2], latest))
                    latest = frame[2];
            }
        }
        finally { await Retire(conn); }
    }

    private static bool Newer(JsonElement candidate, JsonElement? latest)
    {
        if (latest is not { } prior) return true;
        var time = candidate.GetProperty("created_at").GetInt64();
        var before = prior.GetProperty("created_at").GetInt64();
        return time > before || time == before && string.CompareOrdinal(EventId(candidate), EventId(prior)) < 0;
    }

    private bool IsList(JsonElement ev)
    {
        if (!NostrEvent.Verified(ev.GetRawText())) return false;
        var time = ev.GetProperty("created_at").GetInt64();
        return time >= 0 && time <= RelayChatWire.Now + 300 && ev.GetProperty("kind").GetInt32() == 10002 &&
            ev.GetProperty("pubkey").GetString() == daemon;
    }

    private async Task<Connection> Connect(Uri url, int limit, CancellationToken cancel)
    {
        var conn = new Connection(limit);
        using var deadline = CancellationTokenSource.CreateLinkedTokenSource(cancel);
        try
        {
            deadline.CancelAfter(TimeSpan.FromSeconds(15));
            await conn.Socket.ConnectAsync(url, conn.Dialer, deadline.Token);
            string? challenge = null;
            while (challenge is null)
            {
                var frame = await Next(conn, deadline.Token);
                if (Type(frame) == "AUTH") challenge = Reference(frame);
            }
            if (challenge.Length is 0 or > 1024 || System.Text.Encoding.UTF8.GetByteCount(challenge) > 1024) throw new PolicyFailure();
            deadline.CancelAfter(Timeout.InfiniteTimeSpan);
            var signed = await WithSigner(() => sign(22242, RelayChatWire.Now, [["relay", url.AbsoluteUri], ["challenge", challenge]], ""), cancel);
            deadline.CancelAfter(TimeSpan.FromSeconds(15));
            await SendFrame(conn, deadline.Token, "AUTH", signed);
            while (true)
            {
                var frame = await Next(conn, deadline.Token);
                if (Type(frame) == "AUTH") throw new Reconnect();
                if (!Ok(frame, EventId(signed), out bool accepted, out var reason)) continue;
                if (accepted) return conn;
                update(new("closed", Reason: reason));
                throw new PolicyFailure();
            }
        }
        catch { await Retire(conn); throw; }
    }

    private async Task Listen(Connection conn, CancellationToken cancel)
    {
        var id = await Subscribe(conn, new Dictionary<string, object> { ["kinds"] = new[] { 1059 },
            ["#p"] = new[] { author }, ["since"] = RelayChatWire.Now - RelayChatWire.History, ["limit"] = 256 }, cancel);
        lock (gate) conn.Ready = true;
        update(new("ready"));
        while (true)
        {
            var frame = await Next(conn, cancel);
            var type = Type(frame);
            var reference = Reference(frame);
            if (type == "AUTH" || type == "CLOSED" && reference == id)
            {
                lock (gate) conn.Ready = false;
                if (type == "CLOSED") Closed(conn, frame);
                throw new Reconnect();
            }
            if (type == "EOSE" && reference == id && !conn.Live)
            {
                conn.Live = true;
                update(new("live"));
            }
            if (type == "EVENT" && reference == id && frame.GetArrayLength() == 3) await Receive(frame[2], cancel);
            if (type == "OK" && reference is not null && Ok(frame, reference, out var accepted, out var reason))
            {
                string? message;
                lock (gate) pending.Remove(reference, out message);
                if (message is not null) update(new("publication", message, accepted, reason));
            }
        }
    }

    private async Task Receive(JsonElement ev, CancellationToken cancel)
    {
        try
        {
            var now = RelayChatWire.Now;
            if (!RelayChatWire.CheckOuter(ev, author, now) || !outerSeen.Add(EventId(ev))) return;
            var (id, content) = await WithSigner(() => RelayChatWire.Open(ev, author, daemon, 1451, now, decrypt), cancel);
            var run = RelayChatWire.Run(content, session);
            lock (gate)
            {
                if (stopped || !turns.TryGetValue(run.Message, out var previous) || !rumorSeen.Add(id) ||
                    previous is not null && (previous.Run != run.Run || previous.Terminal || !run.Terminal && run.Sequence <= previous.Sequence)) return;
                turns[run.Message] = run;
            }
            update(new("run", run.Message, Run: run));
        }
        catch (Exception ex) when (ex is IOException or InvalidDataException or InvalidOperationException or KeyNotFoundException or FormatException or JsonException or ArgumentException) { }
    }

    private async Task<string> Subscribe(Connection conn, object filter, CancellationToken cancel)
    {
        conn.Subscription = Guid.NewGuid().ToString();
        await SendFrame(conn, cancel, "REQ", conn.Subscription, filter);
        return conn.Subscription;
    }

    private void Closed(Connection conn, JsonElement frame)
    {
        conn.Subscription = null;
        string reason = frame.GetArrayLength() >= 3 && frame[2].ValueKind == JsonValueKind.String ? frame[2].GetString()! : "Invalid CLOSED frame";
        update(new("closed", Reason: reason, Detail: frame.GetArrayLength() >= 4 ? frame[3] : null));
        if (reason.Split(':', 2)[0] is "blocked" or "restricted" or "invalid") throw new PolicyFailure();
        throw new Reconnect();
    }

    private async Task Retire(Connection conn)
    {
        try { await SendClose(conn); }
        finally { conn.Dispose(); }
    }

    private async Task SendClose(Connection conn)
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(2));
        try
        {
            await sends.WaitAsync(deadline.Token);
            try
            {
                if (conn.Subscription is { } id && conn.Socket.State == WebSocketState.Open)
                {
                    conn.Subscription = null;
                    await SendFrame(conn, deadline.Token, "CLOSE", id);
                }
                if (conn.Socket.State == WebSocketState.Open)
                    await conn.Socket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "", deadline.Token);
            }
            finally { sends.Release(); }
        }
        catch (Exception ex) when (ex is OperationCanceledException or WebSocketException or IOException or InvalidOperationException) { }
    }

    private static string? Type(JsonElement frame) => Field(frame, 0);
    private static string? Reference(JsonElement frame) => Field(frame, 1);
    private static string? Field(JsonElement array, int index) => array.ValueKind == JsonValueKind.Array &&
        array.GetArrayLength() > index && array[index].ValueKind == JsonValueKind.String ? array[index].GetString() : null;
    private static string EventId(JsonElement ev) => ev.GetProperty("id").GetString()!;
    private static bool Ok(JsonElement frame, string id, out bool accepted, out string? reason)
    {
        accepted = false; reason = null;
        if (Type(frame) != "OK" || Reference(frame) != id || frame.GetArrayLength() != 4 ||
            frame[2].ValueKind is not (JsonValueKind.True or JsonValueKind.False) || (reason = Field(frame, 3)) is null) return false;
        accepted = frame[2].GetBoolean();
        return true;
    }

    private static async Task SendFrame(Connection conn, CancellationToken cancel, params object[] frame)
    {
        var bytes = JsonSerializer.SerializeToUtf8Bytes(frame);
        if (bytes.Length > conn.Limit) throw new IOException("Relay message limit exceeded.");
        await conn.Socket.SendAsync(bytes.AsMemory(), WebSocketMessageType.Text, true, cancel);
    }

    private static async Task<JsonElement> Next(Connection conn, CancellationToken cancel)
    {
        var bytes = System.Buffers.ArrayPool<byte>.Shared.Rent(ReceiveLimit);
        try
        {
            while (true)
            {
                int written = 0;
                ValueWebSocketReceiveResult result;
                do
                {
                    if (written == ReceiveLimit) throw new PolicyFailure();
                    result = await conn.Socket.ReceiveAsync(bytes.AsMemory(written, ReceiveLimit - written), cancel);
                    if (result.MessageType == WebSocketMessageType.Close) throw new Reconnect();
                    if (result.MessageType != WebSocketMessageType.Text) throw new PolicyFailure();
                    written += result.Count;
                } while (!result.EndOfMessage);
                try
                {
                    using var json = JsonDocument.Parse(bytes.AsMemory(0, written));
                    if (Type(json.RootElement) is not null) return json.RootElement.Clone();
                }
                catch (JsonException) { }
            }
        }
        finally { System.Buffers.ArrayPool<byte>.Shared.Return(bytes); }
    }

    public async ValueTask DisposeAsync()
    {
        Connection? current;
        lock (gate)
        {
            if (stopped) return;
            stopped = true;
            current = active;
            if (current is not null) current.Ready = false;
        }
        // Send CLOSE before cancelling a pending ReceiveAsync, since cancelling
        // a ClientWebSocket receive may abort the connection.
        if (current is not null) await SendClose(current);
        await lifetime.CancelAsync();
        await worker;
        await turn.WaitAsync();
        retireSigner();
        lifetime.Dispose();
    }
}
