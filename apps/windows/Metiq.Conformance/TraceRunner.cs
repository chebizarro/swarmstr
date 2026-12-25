using System.Collections.Concurrent;
using System.Net.WebSockets;
using System.Text;
using System.Text.Json;

namespace Metiq.Conformance;

internal static class TraceRunner
{
    private static readonly byte[] Seed = new byte[32];

    internal static async Task RunAsync(string path, CancellationToken cancel)
    {
        var records = File.ReadLines(path).Where(line => !string.IsNullOrWhiteSpace(line))
            .Select(line => JsonSerializer.Deserialize<JsonElement>(line)).ToArray();
        var scripts = records.Where(r => r.String("side") == "server").GroupBy(r => r.At("generation").GetInt32())
            .Select(g => g.ToArray()).ToArray();
        var clients = records.Where(r => r.String("side") == "client").ToArray();
        int generation = 0;
        var seen = new ConcurrentDictionary<string, TaskCompletionSource>();
        var outcomes = new ConcurrentDictionary<int, TaskCompletionSource>();
        TaskCompletionSource Seen(string id) => seen.GetOrAdd(id, _ => new(TaskCreationOptions.RunContinuationsAsynchronously));
        TaskCompletionSource Outcome(int id) => outcomes.GetOrAdd(id, _ => new(TaskCreationOptions.RunContinuationsAsynchronously));
        var dialSteps = clients.Where(r => r.String("op") == "dial").ToArray();

        await using var server = await LoopbackServer.StartAsync(async context =>
        {
            int index = Interlocked.Increment(ref generation) - 1;
            using var socket = await context.WebSockets.AcceptWebSocketAsync();
            try
            {
                var script = scripts[index];
                var ids = new Dictionary<string, string>();
                var names = script.Where(s => s.String("op") == "expect").Select(s => s.String("method"))
                    .OfType<string>().Where(name => name != "connect").Distinct().ToArray();
                foreach (var step in script)
                {
                    var alias = step.String("id");
                    switch (step.String("op"))
                    {
                        case "expect":
                            var (request, binary) = await LoopbackServer.Read(socket, cancel);
                            Check.That(request.String("type") == "req" && request.String("method") == step.String("method") &&
                                request.String("id") is { Length: > 0 }, "unexpected request");
                            Check.Equal(step.At("params"), request.At("params"), "unexpected request parameters");
                            if (step.String("binary") is { } expectedBinary)
                                Check.That(binary is not null && binary.SequenceEqual(Encoding.UTF8.GetBytes(expectedBinary)), "incorrect binary body");
                            else Check.That(binary is null, "unexpected binary request");
                            ids.Add(alias!, request.String("id")!);
                            Seen(alias!).TrySetResult();
                            break;
                        case "hello":
                            var hello = new Dictionary<string, object?>
                            {
                                ["type"] = "hello-ok", ["protocol"] = step.At("max").ValueKind == JsonValueKind.Number ? step.At("max").GetInt32() : 4,
                                ["server"] = new { connId = (index + 1).ToString() },
                                ["features"] = new { methods = names, events = step.At("events").ValueKind == JsonValueKind.Array ? step.At("events").Strings() : [],
                                    chatHistoryDelta = step.String("kind") == "delta" },
                                ["auth"] = new { role = step.String("role") ?? "operator",
                                    scopes = step.At("scopes").ValueKind == JsonValueKind.Array ? step.At("scopes").Strings() : null }
                            };
                            if (step.At("pad").ValueKind == JsonValueKind.Number) hello.Add("pad", new string('p', step.At("pad").GetInt32()));
                            await LoopbackServer.Send(socket, new { type = "res", id = ids[alias!], ok = true, payload = hello }, cancel);
                            break;
                        case "reply":
                            object response = step.String("error") is { } code
                                ? new { type = "res", id = ids[alias!], ok = false, error = new { code, message = "fixture" } }
                                : new { type = "res", id = ids[alias!], ok = true, payload = step.At("payload") };
                            await LoopbackServer.Send(socket, response, cancel);
                            break;
                        case "push":
                            await LoopbackServer.Send(socket, new { type = "event", @event = step.String("event"), payload = step.At("payload") }, cancel);
                            break;
                        case "close":
                            await socket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "", cancel);
                            break;
                        default: throw new InvalidDataException("unhandled server trace operation");
                    }
                }
                try
                {
                    var (last, _) = await LoopbackServer.Read(socket, cancel);
                    Check.That(last.ValueKind == JsonValueKind.Undefined, "unexpected frame before client close");
                }
                catch (WebSocketException) when (dialSteps[index].String("error") is not null ||
                    clients.Any(s => s.String("op") == "closed" && s.String("error") == "overflow")) { }
                Outcome(index).TrySetResult();
            }
            catch (Exception error)
            {
                Outcome(index).TrySetException(error);
                socket.Abort();
            }
        }, cancel);

        Gateway? connection = null, stale = null;
        var profile = new ProfileStore();
        var preview = new ChatPreview();
        var history = new Dictionary<string, HistoryCheckpoint>();
        var calls = new Dictionary<string, Task<JsonElement>>();
        FixtureCapture? capture = null;
        int dial = 0;
        try
        {
            foreach (var step in clients)
            {
                cancel.ThrowIfCancellationRequested();
                string? id = step.String("id"), method = step.String("method"), error = step.String("error");
                var parameters = step.At("params");
                var expected = step.At("payload");
                switch (step.String("op"))
                {
                    case "dial":
                        if (connection is not null) { stale = connection; await stale.DisposeAsync(); }
                        connection = null;
                        dial++;
                        
                        {
                            var socket = new ClientWebSocket();
                            try
                            {
                                await socket.ConnectAsync(server.Address, cancel);
                                var buffer = clients.FirstOrDefault(s => s.String("op") == "subscribe" && s.At("buffer").ValueKind == JsonValueKind.Number);
                                connection = await Gateway.HandshakeAsync(socket, null, () => (new DeviceIdentity(Seed), "deviceToken", "fixture"), cancel,
                                    role: step.String("role") ?? "operator", min: Int(step, "min", 4), max: Int(step, "max", 4),
                                    buffer: Int(buffer, "buffer", 32));
                                Check.That(error is null, "unexpected dial success");
                                if (step.At("scopes").ValueKind == JsonValueKind.Array)
                                    Check.That(connection.Scopes.SequenceEqual(step.At("scopes").Strings()), "incorrect grant");
                            }
                            catch (GatewayException e) when (e.Code == error) { socket.Dispose(); }
                            catch { socket.Dispose(); throw; }
                        }
                        break;
                    case "subscribe":
                        await connection!.SubscribeAsync(step.At("events").Strings(), cancel);
                        break;
                    case "start":
                        calls.Add(id!, connection!.CallAsync(method!, parameters, cancel));
                        break;
                    case "seen":
                        await Seen(id!).Task.WaitAsync(cancel);
                        break;
                    case "await":
                        await Call(calls[id!], expected, error);
                        break;
                    case "call":
                        var binary = step.String("binary") is { } value ? Encoding.UTF8.GetBytes(value) : null;
                        await Call(connection!.CallFrameAsync(method!, parameters, binary, cancel), expected, error);
                        break;
                    case "event":
                        var item = await connection!.Events.ReadAsync(cancel);
                        Check.That(item.Name == step.String("event"), "wrong event ordering");
                        Check.Equal(expected, item.Payload, "wrong event payload");
                        if (item.Name == "chat")
                        {
                            var state = preview.Apply(item.Payload);
                            if (step.String("text") is { } text) Check.That(state.Text == text, "chat text");
                            if (step.String("state") is { } status) Check.That(state.State == status, "chat state");
                            if (step.At("terminal").ValueKind is JsonValueKind.True or JsonValueKind.False)
                                Check.That(state.Terminal == step.At("terminal").GetBoolean(), "chat terminal fence");
                        }
                        break;
                    case "closed":
                        var reason = await connection!.Completion.WaitAsync(cancel);
                        if (error is not null) Check.That(reason == error, "wrong closure reason: " + reason);
                        break;
                    case "close":
                        await connection!.DisposeAsync();
                        await connection.DisposeAsync();
                        break;
                    case "interrupt": Check.That(preview.Interrupt() == step.At("interrupted").GetBoolean(), "interrupt"); break;
                    case "stale":
                        await Call(stale!.CallAsync("sessions.list", null, cancel), default, "closed");
                        break;
                    case "history":
                        var session = step.String("session")!;
                        if (!history.TryGetValue(session, out var checkpoint))
                            history.Add(session, checkpoint = new HistoryCheckpoint(session));
                        var received = await connection!.CallAsync("chat.history", checkpoint.Request(connection.HistoryDelta), cancel);
                        var (kind, entries) = checkpoint.Accept(received);
                        Check.That(kind == step.String("kind") && entries.GetArrayLength() == Int(step, "count", 0), "history reconciliation");
                        break;
                    case "profileSave":
                        try
                        {
                            profile.Save(NativeProfile.Parse(parameters.GetRawText()));
                            if (error is not null) throw new InvalidOperationException("profile accepted");
                        }
                        catch (InvalidDataException) when (error == "profile") { }
                        break;
                    case "profileLoad":
                        var loaded = profile.Find(id!);
                        if (error == "profile-not-found") Check.That(loaded is null, "profile still exists");
                        else Check.Equal(expected, JsonSerializer.SerializeToElement(loaded), "profile mismatch");
                        break;
                    case "profileRemove": profile.Remove(id!); break;
                    case "restart":
                        connection = null;
                        stale = null;
                        preview = new ChatPreview();
                        history.Clear();
                        calls.Clear();
                        break;
                    case "capture": capture = new FixtureCapture(parameters); break;
                    case "quitCapture":
                        await capture!.CancelAndReport(connection!, cancel);
                        await connection!.DisposeAsync();
                        break;
                    default: throw new InvalidDataException("unhandled client trace operation");
                }
            }
            Check.That(dial == scripts.Length, "generation count differs");
            for (int i = 0; i < dial; i++) await Outcome(i).Task.WaitAsync(cancel);
        }
        finally
        {
            capture?.Dispose();
            if (connection is not null) await connection.DisposeAsync();
        }
    }

    private static int Int(JsonElement step, string name, int fallback) =>
        step.At(name) is { ValueKind: JsonValueKind.Number } n ? n.GetInt32() : fallback;

    private static async Task Call(Task<JsonElement> call, JsonElement expected, string? error)
    {
        try
        {
            var result = await call;
            Check.That(error is null, "unexpected call success");
            Check.Equal(expected, result, "incorrect call response");
        }
        catch (GatewayException e) when (e.Code == error) { }
    }

    // Synthetic admitted adapter boundary, not capture support in the app.
    private sealed class FixtureCapture : IDisposable
    {
        private readonly JsonElement ids;
        private readonly CancellationTokenSource adapter = new();
        private readonly Task work;
        private readonly TaskCompletionSource cancelled = new(TaskCreationOptions.RunContinuationsAsynchronously);
        internal FixtureCapture(JsonElement ids)
        {
            this.ids = ids;
            work = Run();
        }
        private async Task Run()
        {
            using var registration = adapter.Token.Register(() => cancelled.TrySetResult());
            await cancelled.Task;
        }
        internal async Task CancelAndReport(Gateway gateway, CancellationToken cancel)
        {
            adapter.Cancel();
            await work.WaitAsync(cancel);
            var reply = await gateway.CallAsync("node.invoke.result", new
            {
                node_id = ids.String("node_id"), run_id = ids.String("run_id"), status = "cancelled", error = "cancelled"
            }, cancel);
            Check.That(reply.At("ok").ValueKind == JsonValueKind.True && reply.String("run_id") == ids.String("run_id") &&
                reply.String("node_id") == ids.String("node_id") && reply.String("status") == "cancelled", "capture cancellation unconfirmed");
        }
        public void Dispose() { adapter.Cancel(); adapter.Dispose(); }
    }
}
