#if DEBUG
using Microsoft.UI.Dispatching;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal static class TrayEngineCheck
{
    // Runs under the console user without opening profiles, using the real shell APIs.
    internal static void Run(DesktopApp app, DispatcherQueue queue, string directory)
    {
        Window window = new() { Title = "Metiq Tray Verification", Content = new TextBlock { Text = "Metiq tray verification" } };
        window.Activate();
        OSIntegration tray = new(queue, WinRT.Interop.WindowNative.GetWindowHandle(window), window.Activate, _ => { },
            () => [("Open", window.Activate)], enableNotifications: false);
        bool finished = false;
        void Finish(string state)
        {
            if (finished) return;
            finished = true;
            tray.Dispose();
            File.WriteAllText(Path.Combine(directory, state), "");
            app.Exit();
        }
        window.Closed += (_, _) => Finish("closed");
        if (!tray.HasTray) { Finish("tray-unavailable"); return; }
        tray.TrayRecreated += () => queue.TryEnqueue(() => Finish("recreated"));
        File.WriteAllText(Path.Combine(directory, "registered"), "");
    }
}
#endif
