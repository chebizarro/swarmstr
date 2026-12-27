#if DEBUG
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.Web.WebView2.Core;

namespace Metiq.App;

internal static class WebComponentEngineChecks
{
    private const string BoardFramePath = "/__metiq__/board/session/widget/index.html?bt=fixture";
    private const string BoardFrameHeaders = "Content-Type: text/html; charset=utf-8\r\nContent-Security-Policy: " +
        "default-src 'none'; script-src 'unsafe-inline'; connect-src 'none'; webrtc 'block'; " +
        "frame-src 'none'; sandbox allow-scripts\r\n";

    internal static async Task RunAsync(string result, string traces)
    {
        var root = new Grid();
        var window = new Window { Title = "Metiq Web Component Check", Content = root };
        window.Activate();
        var rows = new List<string>();
        try
        {
            if (!WebComponentHost.EngineAvailable) throw new InvalidOperationException("No WebView2 runtime");
            await Check("WebComponentCannotReadCredentials", async () =>
            {
                await using var host = await RequireHost("<title>isolated</title>");
                var core = Attach(host).CoreWebView2;
                if (!core.Profile.IsInPrivateModeEnabled || core.Settings.AreHostObjectsAllowed ||
                    await core.ExecuteScriptAsync("typeof gateway !== 'undefined' || !!document.cookie") != "false")
                    throw new InvalidOperationException("Unexpected credential context");
            });
            await Check("WebComponentNavigationLocked", async () =>
            {
                await using var host = await RequireHost("<title>locked</title>");
                var view = Attach(host);
                var core = view.CoreWebView2;
                string original = core.Source;
                if (!original.EndsWith(".metiq.invalid/index", StringComparison.Ordinal))
                    throw new InvalidOperationException($"Unexpected starting document: {original}");
                ulong? rejected = null;
                var completed = new TaskCompletionSource<CoreWebView2NavigationCompletedEventArgs>(TaskCreationOptions.RunContinuationsAsynchronously);
                core.NavigationStarting += (_, e) =>
                {
                    if (e.Uri == "https://invalid.example/" && e.Cancel) rejected = e.NavigationId;
                };
                core.NavigationCompleted += (_, e) =>
                {
                    if (e.NavigationId == rejected) completed.TrySetResult(e);
                };
                await core.ExecuteScriptAsync("location.assign('https://invalid.example/')");
                var outcome = await completed.Task.WaitAsync(TimeSpan.FromSeconds(10));
                if (outcome.IsSuccess || outcome.WebErrorStatus != CoreWebView2WebErrorStatus.OperationCanceled ||
                    core.Source != original || await core.ExecuteScriptAsync("document.title") != "\"locked\"")
                    throw new InvalidOperationException($"Unexpected navigation result: {outcome.WebErrorStatus}, source {core.Source}");
            });
            await Check("WebComponentNetworkDeniedByDefault", async () =>
            {
                await using var denied = new HTTPFixture();
                await using var granted = new HTTPFixture();
                await using var host = await RequireHost("<title>network</title>", [granted.Origin]);
                var core = Attach(host).CoreWebView2;
                var completed = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
                core.DocumentTitleChanged += (_, _) =>
                {
                    if (core.DocumentTitle.StartsWith("network:", StringComparison.Ordinal))
                        completed.TrySetResult(core.DocumentTitle == "network:false,false,false,false,true,true");
                };
                await core.ExecuteScriptAsync($$"""
                    (async () => {
                      const denied = '{{denied.Origin}}fixture', granted = '{{granted.Origin}}fixture';
                      const fetchOK = u => fetch(u).then(r => r.ok, () => false);
                      const xhrOK = u => new Promise(done => {
                        const x = new XMLHttpRequest(); x.onload = () => done(x.status === 200);
                        x.onerror = () => done(false); x.open('GET', u); x.send();
                      });
                      const wsOK = u => new Promise(done => {
                        try { const ws = new WebSocket(u.replace('http:', 'ws:')); ws.onerror = () => done(false);
                              ws.onopen = () => { ws.close(); done(true); }; } catch { done(false); }
                      });
                      const imgOK = u => new Promise(done => {
                        const img = new Image(); img.onerror = () => done(false); img.onload = () => done(true); img.src = u;
                      });
                      const frame = document.createElement('iframe'); frame.src = denied; document.body.append(frame);
                      const values = await Promise.all([fetchOK(denied), xhrOK(denied), wsOK(denied), imgOK(denied),
                                                        fetchOK(granted), xhrOK(granted)]);
                      document.title = 'network:' + values.join(',');
                    })();
                    """);
                if (!await completed.Task.WaitAsync(TimeSpan.FromSeconds(10)) || denied.Requests != 0 || granted.Requests != 2)
                    throw new InvalidOperationException($"Unexpected HTTP fixture traffic: {denied.Requests}/{granted.Requests}");
            });
            await Check("BoardFrameBridgeRejectsForeignFrame", async () =>
            {
                const string rendered = """
                    <title>Checking board sender</title><iframe id="other" title="Foreign sender fixture"></iframe><script>
                    const request = {source:'metiq-board-widget', type:'request', method:'prompt.authorize', params:{}};
                    const other = document.getElementById('other').contentWindow;
                    if (!other || other === window) throw Error('Missing separate frame');
                    dispatchEvent(new MessageEvent('message', {source:other, data:{...request, id:'foreign'}}));
                    addEventListener('message', event => {
                        if (event.data.source === 'metiq-board-host' && event.data.id === 'own') document.title = 'sender verified';
                    });
                    postMessage({...request, id:'own'}, '*');
                    </script>
                    """;
                await using var frame = new HTTPFixture(rendered, BoardFrameHeaders);
                var ids = new List<string?>();
                await using var host = await WebComponentHost.MakeBoardAsync(new Uri(frame.Origin, BoardFramePath), [],
                    _ => true, request =>
                    {
                        ids.Add(request.Id.GetString());
                        return Task.FromResult<JsonElement?>(JsonSerializer.SerializeToElement(new
                            { source = "metiq-board-host", type = "response", id = request.Id, ok = true }));
                    }) ?? throw new InvalidOperationException("Board unavailable");
                var core = Attach(host).CoreWebView2;
                var complete = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
                void Observe() { if (core.DocumentTitle == "sender verified") complete.TrySetResult(); }
                core.DocumentTitleChanged += (_, _) => Observe();
                Observe();
                await complete.Task.WaitAsync(TimeSpan.FromSeconds(10));
                if (!ids.SequenceEqual(new[] { "own" }) || frame.Requests != 1)
                    throw new InvalidOperationException("Foreign board sender reached native dispatch");
            });
            await Check("BoardScriptedHostNetworkDenied", async () =>
            {
                await using var denied = new HTTPFixture();
                string rendered = $$"""
                    <title>Checking board isolation</title><script>
                    const rtcDisabled = ['RTCPeerConnection','webkitRTCPeerConnection'].every(name => {
                        const property = Object.getOwnPropertyDescriptor(globalThis, name);
                        return typeof globalThis[name] === 'undefined' &&
                            property?.configurable === false && property.writable === false;
                    });
                    const target = '{{denied.Origin}}fixture';
                    const xhr = new Promise(done => {
                        const request = new XMLHttpRequest();
                        request.onerror = () => done(false); request.onload = () => done(true);
                        request.open('GET', target); request.send();
                    });
                    const ws = new Promise(done => {
                        try {
                            const socket = new WebSocket(target.replace('http:', 'ws:'));
                            socket.onerror = () => done(false);
                            socket.onopen = () => { socket.close(); done(true); };
                        } catch { done(false); }
                    });
                    Promise.all([fetch(target).then(() => true, () => false), xhr, ws]).then(results => {
                        document.title = 'board:' + [rtcDisabled, ...results].join(',');
                    });
                    </script>
                    """;
                await using var frame = new HTTPFixture(rendered, BoardFrameHeaders);
                await using var host = await WebComponentHost.MakeBoardAsync(new Uri(frame.Origin, BoardFramePath), [],
                    _ => true, _ => Task.FromResult<JsonElement?>(null)) ?? throw new InvalidOperationException("Board unavailable");
                var core = Attach(host).CoreWebView2;
                var completed = new TaskCompletionSource<string>(TaskCreationOptions.RunContinuationsAsynchronously);
                void Observe()
                {
                    if (core.DocumentTitle.StartsWith("board:", StringComparison.Ordinal)) completed.TrySetResult(core.DocumentTitle);
                }
                core.DocumentTitleChanged += (_, _) => Observe();
                Observe();
                if (await completed.Task.WaitAsync(TimeSpan.FromSeconds(10)) != "board:true,false,false,false" ||
                    frame.Requests != 1 || denied.Requests != 0)
                    throw new InvalidOperationException($"Board isolation failed: {core.DocumentTitle}; requests: {frame.Requests}/{denied.Requests}");
            });
            await Check("McpAppCannotStartTcpTurn", () =>
                CheckTcpTurn(html => RequireHost(html, lockRtc: true)));
            await Check("BoardScriptedHostCannotStartTcpTurn", async () =>
            {
                HTTPFixture? frame = null;
                try
                {
                    await CheckTcpTurn(async html =>
                    {
                        frame = new HTTPFixture(html, BoardFrameHeaders);
                        return await WebComponentHost.MakeBoardAsync(new Uri(frame.Origin, BoardFramePath), [],
                            _ => true, _ => Task.FromResult<JsonElement?>(null))
                            ?? throw new InvalidOperationException("Board unavailable");
                    });
                    if (frame?.Requests != 1) throw new InvalidOperationException($"Unexpected board loads: {frame?.Requests}");
                }
                finally { if (frame is not null) await frame.DisposeAsync(); }
            });
            await Check("McpAppReadOnlyViewCannotCallTool", async () =>
            {
                string html = File.ReadAllText(Path.Combine(traces, "mcp-read-only.html"));
                var payload = JsonSerializer.SerializeToElement(new
                {
                    messageSupported = false, updateModelContextSupported = false,
                    toolResultPayload = new { structuredContent = new { result = "clock" } }
                });
                List<string> methods = [];
                var dispatch = McpApps.CreateBridge(payload, "session", "view", () => true, (_, _) => true,
                    (_, method, args) =>
                    {
                        methods.Add(method);
                        if (method != "mcp.app.readResource" || !Equals(args["sessionKey"], "session") ||
                            !Equals(args["viewId"], "view") || ((JsonElement)args["uri"]).GetString() != "ui://clock/view")
                            throw new InvalidOperationException($"Unexpected read-only RPC: {method}");
                        return Task.FromResult(JsonSerializer.SerializeToElement(new { contents = Array.Empty<object>() }));
                    });
                await using var host = await RequireHost(html, dispatch: dispatch, lockRtc: true);
                var core = Attach(host).CoreWebView2;
                var completed = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
                void Observe()
                {
                    if (core.DocumentTitle == "WebComponent:read-only verified") completed.TrySetResult();
                }
                core.DocumentTitleChanged += (_, _) => Observe();
                Observe();
                await completed.Task.WaitAsync(TimeSpan.FromSeconds(10));
                if (!methods.SequenceEqual(["mcp.app.readResource"]))
                    throw new InvalidOperationException($"Unexpected RPCs: {string.Join(", ", methods)}");
            });
            await Check("WebBridgeRejectsUnknownVerb", async () =>
            {
                foreach (var (name, kind, count) in new[] { ("board", WebComponentBridge.Kind.Board, 4), ("mcp", WebComponentBridge.Kind.Mcp, 2) })
                {
                    var incoming = File.ReadLines(Path.Combine(traces, name + "-bridge.jsonl")).Select(line =>
                    {
                        using var doc = JsonDocument.Parse(line);
                        return doc.RootElement.Clone();
                    }).Where(row => row.GetProperty("direction").GetString() == "view-to-host")
                      .Select(row => row.GetProperty("message").GetRawText()).ToArray();
                    if (incoming.Length != count || incoming.Any(message => WebComponentBridge.Decode(kind, message) is null))
                        throw new InvalidOperationException("Trace schema rejected");
                    if (kind == WebComponentBridge.Kind.Board) continue;
                    var accepted = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
                    List<WebComponentBridge.Verb> actual = [];
                    await using var host = await RequireHost("<title>bridge</title>", dispatch: request =>
                    {
                        actual.Add(request.Verb);
                        if (actual.Count == count) accepted.TrySetResult();
                        return Task.FromResult<JsonElement?>(null);
                    });
                    var view = Attach(host);
                    await view.CoreWebView2.ExecuteScriptAsync("postMessage({jsonrpc:'2.0',id:123,method:'gateway/call'}, '*');" +
                        string.Concat(incoming.Select(message => $"postMessage({message}, '*');")));
                    await accepted.Task.WaitAsync(TimeSpan.FromSeconds(10));
                    if (!actual.SequenceEqual([WebComponentBridge.Verb.Initialize, WebComponentBridge.Verb.Initialized]))
                        throw new InvalidOperationException("Unexpected bridge dispatch");
                }
            });
        }
        catch (Exception ex) { rows.Add("FAIL fixture: " + ex); }
        finally
        {
            File.WriteAllLines(result + ".pending", rows);
            File.Move(result + ".pending", result, true);
            window.Close();
            Application.Current.Exit();
        }

        async Task CheckTcpTurn(Func<string, Task<WebComponentHost>> createHost)
        {
            using var tcp = new TcpListener(IPAddress.Loopback, 0);
            tcp.Start();
            int port = ((IPEndPoint)tcp.LocalEndpoint).Port;
            string fixture = $$"""
                <title>checking RTC</title><script>
                try {
                    const pc = new RTCPeerConnection({iceTransportPolicy:'relay', iceServers:[{
                        urls:'turn:127.0.0.1:{{port}}?transport=tcp', username:'fixture', credential:'fixture'
                    }]});
                    pc.createDataChannel('fixture');
                    pc.setLocalDescription();
                    document.title='rtc:enabled';
                } catch {
                    const names=['RTCPeerConnection','webkitRTCPeerConnection'];
                    document.title=names.every(n => typeof globalThis[n] === 'undefined' &&
                        Object.getOwnPropertyDescriptor(globalThis,n)?.configurable === false) ? 'rtc:blocked' : 'rtc:unverified';
                }
                </script>
                """;
            var host = await createHost(fixture);
            var view = Attach(host);
            var core = view.CoreWebView2;
            using var browser = Process.GetProcessById(checked((int)core.BrowserProcessId));
            string folder = host.UserDataFolder ?? throw new InvalidOperationException("No owned UDF");
            // Open a process handle before closing so process identity cannot
            // be confused with a recycled PID.
            _ = browser.Handle;
            string? result = null;
            try
            {
                if (!Directory.Exists(folder)) throw new InvalidOperationException("UDF was not created");
                var finished = new TaskCompletionSource<string>(TaskCreationOptions.RunContinuationsAsynchronously);
                void Observe()
                {
                    if (core.DocumentTitle.StartsWith("rtc:", StringComparison.Ordinal))
                        finished.TrySetResult(core.DocumentTitle);
                }
                core.DocumentTitleChanged += (_, _) => Observe();
                Observe();
                result = await finished.Task.WaitAsync(TimeSpan.FromSeconds(10));
                if (result != "rtc:blocked" || tcp.Pending())
                    throw new InvalidOperationException($"RTC startup was not blocked: {result}");
            }
            finally
            {
                root.Children.Remove(view);
                try { await host.DisposeAsync(); }
                catch (TimeoutException ex)
                {
                    throw new InvalidOperationException($"BrowserProcessExited missing: pid={browser.Id}, " +
                        $"osExited={browser.HasExited}, udfExists={Directory.Exists(folder)}, documentTitle={result}", ex);
                }
            }
            if (!browser.HasExited || Directory.Exists(folder) || tcp.Pending())
                throw new InvalidOperationException($"Unexpected teardown: osExited={browser.HasExited}, udfExists={Directory.Exists(folder)}, tcpPending={tcp.Pending()}");
        }

        async Task Check(string name, Func<Task> check)
        {
            try { await check(); rows.Add("PASS " + name); }
            catch (Exception ex) { rows.Add("FAIL " + name + ": " + ex); }
            finally { root.Children.Clear(); }
        }
        WebView2 Attach(WebComponentHost host)
        {
            var view = (WebView2)host.View;
            root.Children.Add(view);
            return view;
        }
        async Task<WebComponentHost> RequireHost(string html, Uri[]? origins = null,
            Func<WebComponentBridge.Request, Task<JsonElement?>>? dispatch = null, bool lockRtc = false)
        {
            dispatch ??= _ => Task.FromResult<JsonElement?>(null);
            var host = lockRtc ? await WebComponentHost.MakeMcpViewAsync(html, _ => true, dispatch) :
                await WebComponentHost.MakeMcpAsync(html, origins ?? [], _ => true, dispatch);
            if (host is null) throw new InvalidOperationException("WebView2 initialization failed");
            var web = (WebView2)host.View;
            var loaded = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            web.CoreWebView2.NavigationCompleted += (_, e) => loaded.TrySetResult(e.IsSuccess);
            if (web.CoreWebView2.DocumentTitle.Length != 0) loaded.TrySetResult(true);
            try
            {
                if (!await loaded.Task.WaitAsync(TimeSpan.FromSeconds(10))) throw new InvalidOperationException("Content failed to load");
                return host;
            }
            catch { await host.DisposeAsync(); throw; }
        }
    }

    private sealed class HTTPFixture : IAsyncDisposable
    {
        private readonly TcpListener listener = new(IPAddress.Loopback, 0);
        private readonly CancellationTokenSource stop = new();
        private readonly Task server;
        private readonly byte[] response;
        private int requests;
        internal int Requests => Volatile.Read(ref requests);
        internal Uri Origin => new($"http://127.0.0.1:{((IPEndPoint)listener.LocalEndpoint).Port}/");
        internal HTTPFixture(string body = "ok", string headers = "Access-Control-Allow-Origin: *\r\n")
        {
            var payload = Encoding.UTF8.GetBytes(body);
            response = [.. Encoding.ASCII.GetBytes($"HTTP/1.1 200 OK\r\nContent-Length: {payload.Length}\r\n{headers}Connection: close\r\n\r\n"), .. payload];
            listener.Start();
            server = ServeAsync();
        }
        private async Task ServeAsync()
        {
            try
            {
                while (!stop.IsCancellationRequested)
                {
                    using var client = await listener.AcceptTcpClientAsync(stop.Token).ConfigureAwait(false);
                    var stream = client.GetStream();
                    var input = new byte[8192];
                    if (await stream.ReadAsync(input, stop.Token).ConfigureAwait(false) == 0) continue;
                    Interlocked.Increment(ref requests);
                    await stream.WriteAsync(response, stop.Token).ConfigureAwait(false);
                }
            }
            catch (OperationCanceledException) when (stop.IsCancellationRequested) { }
        }
        public async ValueTask DisposeAsync()
        {
            stop.Cancel();
            try { await server.ConfigureAwait(false); }
            finally { listener.Stop(); stop.Dispose(); }
        }
    }
}
#endif
