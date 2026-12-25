#if DEBUG
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal static class WebComponentEngineChecks
{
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
                var blocked = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
                core.NavigationStarting += (_, e) =>
                {
                    if (e.Uri == "https://invalid.example/" && e.Cancel) blocked.TrySetResult();
                };
                await core.ExecuteScriptAsync("location.assign('https://invalid.example/')");
                await blocked.Task.WaitAsync(TimeSpan.FromSeconds(10));
                if (!core.Source.EndsWith(".metiq.invalid/index", StringComparison.Ordinal))
                    throw new InvalidOperationException("Document navigated away");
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
            await Check("McpAppCannotStartTcpTurn", async () =>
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
                var host = await RequireHost(fixture, lockRtc: true);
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
                    result = await core.ExecuteScriptAsync("document.title");
                    if (result != "\"rtc:blocked\"" || tcp.Pending())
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
        private int requests;
        internal int Requests => Volatile.Read(ref requests);
        internal Uri Origin => new($"http://127.0.0.1:{((IPEndPoint)listener.LocalEndpoint).Port}/");
        internal HTTPFixture() { listener.Start(); server = ServeAsync(); }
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
                    await stream.WriteAsync(Encoding.ASCII.GetBytes("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n" +
                        "Access-Control-Allow-Origin: *\r\nConnection: close\r\n\r\nok"), stop.Token).ConfigureAwait(false);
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
