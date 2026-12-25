using System.Runtime.InteropServices;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.Web.WebView2.Core;
using Windows.System;

namespace Metiq.App;

/// One static document, in its own private, disposable profile. Use on the UI thread.
internal sealed class WebComponentHost : IDisposable
{
    internal static bool EngineAvailable { get; } = ProbeRuntime();

    private readonly WebView2 view = new();
    private bool initialDocument = true;
    private bool disposed;
    private CoreWebView2Profile? ownedProfile;
    internal FrameworkElement View => view;

    internal static async Task<WebComponentHost?> MakeStaticAsync(string html)
    {
        if (!EngineAvailable) return null;
        var host = new WebComponentHost();
        try
        {
            var data = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
                "Metiq", "Desktop", "WebComponentProfiles");
            var environment = await CoreWebView2Environment.CreateWithOptionsAsync(null, data, new CoreWebView2EnvironmentOptions());
            var options = environment.CreateCoreWebView2ControllerOptions();
            options.ProfileName = Guid.NewGuid().ToString("N");
            options.IsInPrivateModeEnabled = true;
            await host.view.EnsureCoreWebView2Async(environment, options);
            var core = host.view.CoreWebView2;
            if (!core.Profile.IsInPrivateModeEnabled || core.Profile.ProfileName != options.ProfileName)
            {
                // Never delete a profile whose ownership was not established.
                host.Dispose();
                return null;
            }
            host.ownedProfile = core.Profile;
            core.Settings.IsScriptEnabled = false;
            core.Settings.IsWebMessageEnabled = false;
            core.Settings.AreHostObjectsAllowed = false;
            core.Settings.AreDevToolsEnabled = false;
            core.Settings.AreDefaultContextMenusEnabled = false;
            core.Settings.AreBrowserAcceleratorKeysEnabled = false;
            core.NavigationStarting += host.NavigationStarting;
            core.FrameNavigationStarting += (_, args) => args.Cancel = true;
            core.NewWindowRequested += (_, args) => args.Handled = true;
            core.DownloadStarting += (_, args) => { args.Handled = true; args.Cancel = true; };
            core.PermissionRequested += (_, args) => { args.SavesInProfile = false; args.State = CoreWebView2PermissionState.Deny; };
            core.AddWebResourceRequestedFilter("*", CoreWebView2WebResourceContext.All, CoreWebView2WebResourceRequestSourceKinds.All);
            core.WebResourceRequested += (_, args) =>
            {
                if (!args.Request.Uri.StartsWith("data:", StringComparison.Ordinal) && args.Request.Uri != "about:blank")
                    args.Response = environment.CreateWebResourceResponse(null, 403, "Forbidden", "");
            };
            core.NavigateToString("""
                <!doctype html><meta charset=utf-8>
                <meta http-equiv=Content-Security-Policy content="default-src 'none'; img-src data:;
                style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
                """ + html);
            return host;
        }
        catch (Exception error) when (error is COMException or InvalidOperationException or ArgumentException or IOException)
        {
            host.Dispose();
            return null;
        }
    }

    private async void NavigationStarting(CoreWebView2 sender, CoreWebView2NavigationStartingEventArgs args)
    {
        if (initialDocument)
        {
            initialDocument = false;
            if (!args.IsRedirected && args.Uri == "about:blank") return;
        }
        args.Cancel = true;
        if (args.IsUserInitiated && !args.IsRedirected &&
            Uri.TryCreate(args.Uri, UriKind.Absolute, out var url) && url.Scheme == "https" &&
            url.Host.Length > 0 && url.UserInfo.Length == 0)
        {
            try { await Launcher.LaunchUriAsync(url); }
            catch (COMException) { /* The system browser could not be launched. */ }
        }
    }

    private static bool ProbeRuntime()
    {
        try { return !string.IsNullOrEmpty(CoreWebView2Environment.GetAvailableBrowserVersionString()); }
        catch (Exception error) when (error is COMException or DllNotFoundException or TypeLoadException or FileNotFoundException)
        { return false; }
    }

    public void Dispose()
    {
        if (disposed) return;
        disposed = true;
        try { ownedProfile?.Delete(); }
        finally { view.Close(); }
    }
}
