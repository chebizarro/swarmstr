using System.Diagnostics;
using System.Security.Cryptography;
using System.Text.Json;

namespace Metiq.Conformance;

internal static class LiveGate
{
    // Disposable loopback daemon only: no user's profiles, provider, vault or relay.
    internal static async Task RunAsync(string daemon, CancellationToken cancel)
    {
        var root = Path.Combine(Path.GetTempPath(), "metiq-windows-live-" + Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(root);
        var releaseStream = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        // Shared with the Go live fixture. This seed is synthetic, never an app identity.
        var rawSeed = new byte[32];
        rawSeed[0] = 42;
        var identity = new DeviceIdentity(rawSeed);
        CryptographicOperations.ZeroMemory(rawSeed);
        string shared = Convert.ToHexStringLower(RandomNumberGenerator.GetBytes(32));
        string[] scopes = ["operator.read", "operator.write", "operator.approvals"];
        try
        {
            var relay = new ReplayRelay();
            await using var fixture = await LoopbackServer.StartAsync(async ctx =>
            {
                if (ctx.Request.Path == "/v1/chat/completions")
                {
                    ctx.Response.ContentType = "text/event-stream";
                    await Microsoft.AspNetCore.Http.HttpResponseWritingExtensions.WriteAsync(ctx.Response,
                        "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"contract \"},\"finish_reason\":null}]}\n\n", cancel);
                    await ctx.Response.Body.FlushAsync(cancel);
                    await releaseStream.Task.WaitAsync(cancel);
                    await Microsoft.AspNetCore.Http.HttpResponseWritingExtensions.WriteAsync(ctx.Response,
                        "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", cancel);
                    return;
                }
                if (!ctx.WebSockets.IsWebSocketRequest) { ctx.Response.StatusCode = 404; return; }
                using var ws = await ctx.WebSockets.AcceptWebSocketAsync();
                await relay.RunAsync(ws, cancel);
            }, cancel);

            var boot = Path.Combine(root, "bootstrap.json");
            var config = Path.Combine(root, "config.json");
            var wsUrl = fixture.Address.ToString();
            var provider = new UriBuilder(fixture.Address) { Scheme = "http", Path = "/v1" }.Uri.ToString();
            string workspace = Directory.CreateDirectory(Path.Combine(root, "workspace")).FullName;
            File.WriteAllText(boot, JsonSerializer.Serialize(new
            {
                private_key = Convert.ToHexStringLower(RandomNumberGenerator.GetBytes(32)),
                relays = new[] { wsUrl }, admin_listen_addr = "127.0.0.1:0", gateway_ws_listen_addr = "127.0.0.1:0",
                gateway_ws_token = shared, secret_backend = new { type = "none" }
            }));
            File.WriteAllText(config, JsonSerializer.Serialize(new
            {
                version = 1, relays = new { read = new[] { wsUrl }, write = new[] { wsUrl } },
                agent = new { default_model = "lmstudio/contract-test" },
                agents = new[] { new { id = "main", model = "lmstudio/contract-test", workspace_dir = workspace, enabled_tools = new[] { "my_identity" }, context_window = 8192 } },
                providers = new { lmstudio = new { base_url = provider, extra = new { api = "openai-chat" } } },
                control = new { require_auth = true, legacy_token_fallback = true, admins = new[] { new { pubkey = identity.Id } } },
                storage = new { encrypt = false }
            }));

            var start = new ProcessStartInfo(Path.GetFullPath(daemon))
            {
                UseShellExecute = false, WorkingDirectory = root, RedirectStandardError = true, RedirectStandardOutput = true
            };
            foreach (var arg in new[] { "--bootstrap", boot, "--config", config }) start.ArgumentList.Add(arg);
            // Do not inherit operator credentials, proxy configuration or Metiq overrides.
            var systemRoot = Environment.GetEnvironmentVariable("SystemRoot");
            start.Environment.Clear();
            if (systemRoot is not null) start.Environment["SystemRoot"] = systemRoot;
            foreach (var key in new[] { "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "TMP", "TEMP", "TMPDIR" })
                start.Environment[key] = Directory.CreateDirectory(Path.Combine(root, key)).FullName;
            start.Environment["LMSTUDIO_BASE_URL"] = provider;
            start.Environment["METIQ_AGENT_PROVIDER"] = "http";
            start.Environment["METIQ_AGENT_HTTP_URL"] = provider + "/unexpected-provider";
            using var process = new Process { StartInfo = start, EnableRaisingEvents = true };
            var address = new TaskCompletionSource<string>(TaskCreationOptions.RunContinuationsAsynchronously);
            var ready = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
            const string prefix = "gateway websocket listening on ";
            void Line(object sender, DataReceivedEventArgs args)
            {
                if (args.Data is not { } line) return;
                if (line.IndexOf(prefix, StringComparison.Ordinal) is >= 0 and var index)
                    address.TrySetResult(line[(index + prefix.Length)..].Trim());
                if (line.Contains("metiqd running pubkey=", StringComparison.Ordinal))
                    ready.TrySetResult();
            }
            process.OutputDataReceived += Line;
            process.ErrorDataReceived += Line;
            process.Exited += (_, _) =>
            {
                var error = new InvalidOperationException("Daemon exited before readiness.");
                address.TrySetException(error);
                ready.TrySetException(error);
            };
            Check.That(process.Start(), "daemon did not start");
            try
            {
                process.BeginOutputReadLine();
                process.BeginErrorReadLine();
                await Task.WhenAll(address.Task, ready.Task).WaitAsync(cancel);
                var endpoint = "ws://" + await address.Task + "/ws";
                var binding = NativeProfile.Create(endpoint, false);
                Console.WriteLine("Live stage: issue setup code");
                // Synthetic issuer also owns the device bound into the setup code.
                const string session = "contract-live";
                string code;
                await using (var issuer = await Dial("token", shared, [.. scopes, "operator.admin"]))
                {
                    // Headless reads against the disposable loopback fixture, not WinUI rendering.
                    foreach (var method in new[] {
                        "config.desktopSchema", "config.desktopGet", "channels.list", "channels.status",
                        "plugins.list", "skills.status", "mcp.list", "users.self", "users.list", "agents.list",
                        "tasks.list", "cron.list", "artifacts.list", "health", "status", "usage.status", "diagnostics.doctor",
                    })
                    {
                        var projection = await issuer.CallAsync(method, new { }, cancel);
                        Check.That(projection.ValueKind is JsonValueKind.Object or JsonValueKind.Array,
                            $"G7 fixture read returned no projection: {method}");
                        Console.WriteLine($"G7 fixture read: {method}");
                    }
                    var result = await issuer.CallAsync("device.pair.code", new { scopes }, cancel);
                    code = result.String("code") ?? throw new InvalidDataException("no setup code");
                    // Without a durable session, the legacy agent call streams but has no history to reconcile.
                    var created = await issuer.CallAsync("sessions.create", new { key = session, label = "Windows conformance" }, cancel);
                    Check.That(created.At("ok").ValueKind == JsonValueKind.True && created.String("key") == session,
                        "fixture session was not created");
                }
                Console.WriteLine("Live stage: redeem and stream");
                string token;
                var events = new[] { "chat", "exec.approval.requested", "exec.approval.resolved" };
                await using (var paired = await Dial("bootstrapToken", code, scopes))
                {
                    token = paired.IssuedToken ?? throw new InvalidDataException("no device token");
                    Check.That(paired.Protocol == 4 && paired.Scopes.ToHashSet().SetEquals(scopes) &&
                        !paired.Allows("device.pair.code"), "unexpected paired grant");
                    await paired.SubscribeAsync(events, cancel);
                    Console.WriteLine("Live stage: submit the fixture turn");
                    var accepted = await paired.CallAsync("agent", new { session_id = session, message = "Say contract ok" }, cancel);
                    Console.WriteLine("Live stage: await streamed text and terminal event");
                    var run = accepted.String("run_id") ?? throw new InvalidDataException("no admitted run");
                    var preview = new ChatPreview();
                    while (true)
                    {
                        var item = await paired.Events.ReadAsync(cancel);
                        if (item.Name != "chat" || item.Payload.String("runId") != run) continue;
                        var state = preview.Apply(item.Payload);
                        if (state is { State: "delta", Text: "contract " }) releaseStream.TrySetResult();
                        if (!state.Terminal) continue;
                        Check.That(state.State == "final" && state.Text == "contract ok" && releaseStream.Task.IsCompleted,
                            "unexpected chat stream");
                        break;
                    }
                }
                Console.WriteLine("Live stage: reconnect and reconcile");
                await using var fresh = await Dial("deviceToken", token, scopes);
                await fresh.SubscribeAsync(events, cancel);
                var approvals = await fresh.CallAsync("exec.approval.list", new { }, cancel);
                Check.That(Gateway.Valid("ApprovalListResult", approvals), "invalid approval snapshot");
                Console.WriteLine("Live stage: read durable session history");
                var history = await fresh.CallAsync("chat.history", new { sessionKey = session }, cancel);
                Check.That(new HistoryCheckpoint(session).Accept(history).Entries.GetArrayLength() != 0, "empty history");
                Task<Gateway> Dial(string field, string secret, string[] grant) =>
                    Gateway.DialNetworkAsync(binding, () => (identity, field, secret), cancel, scopes: grant);
            }
            finally
            {
                releaseStream.TrySetCanceled();
                if (!process.HasExited) process.Kill(entireProcessTree: true);
                await process.WaitForExitAsync(CancellationToken.None);
            }
        }
        finally { Directory.Delete(root, recursive: true); }
    }
}
