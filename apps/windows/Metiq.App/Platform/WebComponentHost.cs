using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.Web.WebView2.Core;
using Windows.System;

namespace Metiq.App;

/// One static document, in its own private, disposable profile. Use on the UI thread.
internal sealed class WebComponentHost : IAsyncDisposable
{
    internal static bool EngineAvailable { get; } = ProbeRuntime();

    private readonly WebView2 view = new();
    private bool initialDocument = true;
    private string document = "about:blank";
    private bool scripted;
    private bool confirmingExternalLink;
    private bool disposed;
    private uint browserProcessId;
    private CoreWebView2Environment? ownedEnvironment;
    private readonly TaskCompletionSource browserExited = new(TaskCreationOptions.RunContinuationsAsynchronously);
    private string? dataDirectory;
    internal FrameworkElement View => view;
#if DEBUG
    internal string? UserDataFolder => dataDirectory;
#endif

    internal static Task<WebComponentHost?> MakeStaticAsync(string html) =>
        MakeAsync(html, null, [], null, null);

    internal static Task<WebComponentHost?> MakeMcpAsync(string html, IReadOnlyCollection<Uri> grantedOrigins,
        Func<string, bool> authorize, Func<WebComponentBridge.Request, Task<JsonElement?>> dispatch) =>
        MakeAsync(html, null, grantedOrigins, authorize, dispatch);

    // MCP app views never accept contributed network grants. Defense in depth
    // is specific to this entry point; the W9.6 synthetic grant test is separate.
    internal static Task<WebComponentHost?> MakeMcpViewAsync(string html,
        Func<string, bool> authorize, Func<WebComponentBridge.Request, Task<JsonElement?>> dispatch) =>
        MakeAsync(html, null, [], authorize, dispatch, lockRtc: true);

    internal static Task<WebComponentHost?> MakeBoardAsync(Uri frame, IReadOnlyCollection<Uri> grantedOrigins,
        Func<string, bool> authorize, Func<WebComponentBridge.Request, Task<JsonElement?>> dispatch) =>
        NetworkOrigin(frame) is not null && frame.Fragment.Length == 0 &&
        Regex.IsMatch(frame.AbsolutePath, @"\A/__metiq__/board/[^/]+/[^/]+/index\.html\z", RegexOptions.CultureInvariant) &&
        Regex.IsMatch(frame.Query, @"\A\?bt=[^&]+\z", RegexOptions.CultureInvariant)
            ? MakeAsync(null, frame, grantedOrigins, authorize, dispatch) : Task.FromResult<WebComponentHost?>(null);

    private static async Task<WebComponentHost?> MakeAsync(string? html, Uri? board, IReadOnlyCollection<Uri> grants,
        Func<string, bool>? authorize, Func<WebComponentBridge.Request, Task<JsonElement?>>? dispatch, bool lockRtc = false)
    {
        if (!EngineAvailable) return null;
        var host = new WebComponentHost { scripted = authorize is not null };
        if (host.scripted) host.document = board?.AbsoluteUri ?? $"https://{Guid.NewGuid():N}.metiq.invalid/index";
        var origins = grants.Where(uri => uri.IsAbsoluteUri && uri.AbsolutePath == "/" &&
                uri.Query.Length == 0 && uri.Fragment.Length == 0)
            .Select(NetworkOrigin).OfType<string>().ToHashSet(StringComparer.Ordinal);
        var csp = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; " +
            (host.scripted ? "script-src 'unsafe-inline'; connect-src " + (origins.Count == 0 ? "'none'" : string.Join(' ', origins)) : "");
        if (lockRtc) csp += "; webrtc 'block'; frame-src 'none'; worker-src 'none'";
        var isolatedHeaders = lockRtc ? "\r\nConnection-Allowlist: ()\r\nX-DNS-Prefetch-Control: off" : "";
        var profileRoot = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
            "Metiq", "Desktop", "WebComponentProfiles");
#if DEBUG
        if (Environment.GetEnvironmentVariable("METIQ_W96_PROFILE_ROOT") is { Length: > 0 } testRoot)
            profileRoot = testRoot;
#endif
        var data = Path.Combine(profileRoot, Guid.NewGuid().ToString("N"));
        CoreWebView2Environment? environment = null;
        try
        {
            environment = await CoreWebView2Environment.CreateWithOptionsAsync(null, data, new CoreWebView2EnvironmentOptions
            {
                AllowSingleSignOnUsingOSPrimaryAccount = false,
                AdditionalBrowserArguments = "--force-webrtc-ip-handling-policy=disable_non_proxied_udp" +
                    (lockRtc ? " --enable-features=ConnectionAllowlists,OverrideConnectionAllowlistOriginTrial" : "")
            });
            host.ownedEnvironment = environment;
            host.dataDirectory = data;
            environment.BrowserProcessExited += host.BrowserProcessExited;
            var options = environment.CreateCoreWebView2ControllerOptions();
            options.ProfileName = Guid.NewGuid().ToString("N");
            options.IsInPrivateModeEnabled = true;
            await host.view.EnsureCoreWebView2Async(environment, options);
            var core = host.view.CoreWebView2;
            host.browserProcessId = core.BrowserProcessId;
            if (!core.Profile.IsInPrivateModeEnabled || core.Profile.ProfileName != options.ProfileName ||
                !string.Equals(Path.GetFullPath(environment.UserDataFolder), Path.GetFullPath(data), StringComparison.OrdinalIgnoreCase))
            {
                // Never delete a folder whose ownership was not established.
                host.dataDirectory = null;
                await host.DisposeAsync();
                return null;
            }
            core.Settings.IsScriptEnabled = host.scripted;
            core.Settings.IsWebMessageEnabled = host.scripted;
            core.Settings.AreHostObjectsAllowed = false;
            core.Settings.AreDevToolsEnabled = false;
            core.Settings.AreDefaultContextMenusEnabled = false;
            core.Settings.AreBrowserAcceleratorKeysEnabled = false;
            core.NavigationStarting += host.NavigationStarting;
            core.FrameNavigationStarting += (_, args) => args.Cancel = true;
            core.NewWindowRequested += (_, args) => args.Handled = true;
            core.DownloadStarting += (_, args) => { args.Handled = true; args.Cancel = true; };
            core.PermissionRequested += (_, args) => { args.SavesInProfile = false; args.State = CoreWebView2PermissionState.Deny; };
            core.LaunchingExternalUriScheme += (_, args) => args.Cancel = true;
            core.AddWebResourceRequestedFilter("*", CoreWebView2WebResourceContext.All, CoreWebView2WebResourceRequestSourceKinds.All);
            core.WebResourceRequested += (_, args) =>
            {
                var raw = args.Request.Uri;
                if (raw.StartsWith("data:", StringComparison.Ordinal) || (!host.scripted && raw == host.document)) return;
                if (host.scripted && raw == host.document && args.Request.Method == "GET" &&
                    args.ResourceContext == CoreWebView2WebResourceContext.Document)
                {
                    if (board is not null) return; // The daemon validates this ticket and supplies CSP.
                    args.Response = environment.CreateWebResourceResponse(new MemoryStream(Encoding.UTF8.GetBytes(html!)).AsRandomAccessStream(),
                        200, "OK", $"Content-Type: text/html; charset=utf-8\r\nContent-Security-Policy: {csp}\r\nCache-Control: no-store\r\nReferrer-Policy: no-referrer{isolatedHeaders}");
                    return;
                }
                if (args.ResourceContext != CoreWebView2WebResourceContext.Document &&
                    Uri.TryCreate(raw, UriKind.Absolute, out var uri) && NetworkOrigin(uri) is { } origin && origins.Contains(origin)) return;
                args.Response = environment.CreateWebResourceResponse(null, 403, "Forbidden", "");
            };
            if (host.scripted)
            {
                core.WebMessageReceived += async (_, message) =>
                {
                    if (host.disposed || message.Source != host.document || core.Source != host.document ||
                        WebComponentBridge.Decode(board is null ? WebComponentBridge.Kind.Mcp : WebComponentBridge.Kind.Board,
                            message.WebMessageAsJson) is not { } request || !authorize!(request.Feature)) return;
                    try
                    {
                        if (await dispatch!(request) is { } reply && !host.disposed && core.Source == host.document)
                        {
                            if (reply.ValueKind == JsonValueKind.Array)
                                foreach (var notification in reply.EnumerateArray()) core.PostWebMessageAsJson(notification.GetRawText());
                            else core.PostWebMessageAsJson(reply.GetRawText());
                        }
                    }
                    catch (Exception) { /* No native errors or sensitive request context cross the bridge. */ }
                };
                if (lockRtc)
                    await core.AddScriptToExecuteOnDocumentCreatedAsync("""
                        for (const name of ['RTCPeerConnection', 'webkitRTCPeerConnection']) {
                            Object.defineProperty(globalThis, name, {value: undefined, writable: false, configurable: false});
                        }
                        """);
                await core.AddScriptToExecuteOnDocumentCreatedAsync("""
                    if (window === window.top) {
                        const channel = window.chrome.webview;
                        window.addEventListener('message', event => {
                            if (event.source === window) channel.postMessage(event.data);
                        });
                        channel.addEventListener('message', event => window.postMessage(event.data, '*'));
                    }
                    """);
                core.Navigate(host.document);
            }
            else core.NavigateToString($"<!doctype html><meta charset=utf-8>" +
                $"<meta http-equiv=Content-Security-Policy content=\"{csp}\">" + html);
            return host;
        }
        catch (Exception error) when (error is COMException or InvalidOperationException or ArgumentException or IOException)
        {
            await host.DisposeAsync();
            if (environment is null && Directory.Exists(data)) Directory.Delete(data, recursive: true);
            return null;
        }
    }

    private void BrowserProcessExited(CoreWebView2Environment sender, CoreWebView2BrowserProcessExitedEventArgs args)
    {
        if (args.BrowserProcessId == browserProcessId) browserExited.TrySetResult();
    }

    private static string? NetworkOrigin(Uri uri) =>
        uri.IsAbsoluteUri && uri.UserInfo.Length == 0 && uri.HostNameType is UriHostNameType.Dns or UriHostNameType.IPv4 &&
        (uri.Scheme == "https" || (uri.Scheme == "http" && uri.Host == "127.0.0.1"))
            ? uri.GetComponents(UriComponents.SchemeAndServer, UriFormat.UriEscaped) : null;

    private async void NavigationStarting(CoreWebView2 sender, CoreWebView2NavigationStartingEventArgs args)
    {
        if (initialDocument)
        {
            initialDocument = false;
            if (!args.IsRedirected && args.Uri == document) return;
        }
        args.Cancel = true;
        if (args.IsUserInitiated && !args.IsRedirected &&
            Uri.TryCreate(args.Uri, UriKind.Absolute, out var url) && url.Scheme == "https" &&
            url.Host.Length > 0 && url.UserInfo.Length == 0)
        {
            try
            {
                if (scripted)
                {
                    if (view.XamlRoot is not { } root || confirmingExternalLink) return;
                    confirmingExternalLink = true;
                    try
                    {
                        var result = await new ContentDialog
                        {
                            XamlRoot = root, Title = "Open link in browser?", Content = url.Host,
                            PrimaryButtonText = "Open link", CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close
                        }.ShowAsync();
                        if (disposed || result != ContentDialogResult.Primary) return;
                    }
                    finally { confirmingExternalLink = false; }
                }
                await Launcher.LaunchUriAsync(url);
            }
            catch (COMException) { /* The system browser could not be launched. */ }
        }
    }

    private static bool ProbeRuntime()
    {
        try { return !string.IsNullOrEmpty(CoreWebView2Environment.GetAvailableBrowserVersionString()); }
        catch (Exception error) when (error is COMException or DllNotFoundException or TypeLoadException or FileNotFoundException)
        { return false; }
    }

    public async ValueTask DisposeAsync()
    {
        if (disposed) return;
        disposed = true;
        try
        {
            // This environment has one controller and a dedicated UDF. Let the
            // WinUI control close its own controller; Profile.Delete also closes
            // the underlying CoreWebView2 and is redundant when removing the UDF.
            view.Close();
            // The browser still holds the directory after Close(). Wait for
            // the unique environment's exit rather than racing its file locks.
            if (browserProcessId != 0) await browserExited.Task.WaitAsync(TimeSpan.FromSeconds(10));
            if (dataDirectory is { } path && Directory.Exists(path)) Directory.Delete(path, recursive: true);
        }
        finally
        {
            if (ownedEnvironment is { } environment) environment.BrowserProcessExited -= BrowserProcessExited;
            ownedEnvironment = null;
        }
    }
}
