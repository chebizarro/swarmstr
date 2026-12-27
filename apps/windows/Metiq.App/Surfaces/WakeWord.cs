using Metiq.App.Gateway;
using MetiqWake;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

public partial class DesktopApp
{
    private WakeListener? wakeWord;
    private sealed class NativeWakeDetector : IWakeDetector
    {
        private readonly Spotter spotter = new();
        public bool Detect(byte[] pcm) => spotter.Detect(pcm);
        public void Dispose() => spotter.Dispose();
    }

    internal bool WakeEnabled => wakeWord?.Enabled == true;
    internal bool WakeListening => wakeWord?.Listening == true;
    internal bool WakeUnavailable => wakeWord?.Unavailable == true || !Spotter.Available;

    private void InitializeWakeWord()
    {
        wakeWord = new(() => new AudioEngine(), () => new NativeWakeDetector(), UpdateWakeIndicator);
    }

    private void InitializeWakePreference()
    {
        if (ReadDigit("wake-word") == 1) wakeWord?.SetEnabled(true);
    }

    private void UpdateWakeIndicator()
    {
        integration?.SetListening(WakeListening);
        foreach (var window in windows) window.RenderWake();
    }

    internal void SetWakePreference(bool enabled)
    {
        try { File.WriteAllText(Path.Combine(root, "wake-word"), enabled ? "1" : "0"); }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException)
        {
            if (enabled) { UpdateWakeIndicator(); return; }
        }
        wakeWord?.SetEnabled(enabled);
        UpdateWakeIndicator();
    }

    private static readonly DesktopContract.FeatureRule WakeRule = DesktopContract.Features[DesktopContract.Feature.Feature_wake_word];

    internal void RefreshWakeTarget()
    {
        if (wakeWord is null) return;
        if (quitting || ActiveTalkToggle is not null || !HasTray || statusShell is not { Context: { } context } shell ||
            context.Status != "ready" || context.Connection is not { } connection || !TalkRelay.Available(connection) ||
            Management.Availability(connection, DesktopContract.Method.Method_wake, WakeRule) != ManagementAvailability.Available)
        {
            wakeWord.Bind(null, 0, null);
            return;
        }
        var generation = context.Generation;
        wakeWord.Bind(connection, generation, () =>
        {
            if (shell.Context == context && context.Generation == generation && context.Connection == connection)
                _ = shell.OpenWakeTalk(connection);
        });
    }
}

internal sealed partial class Shell
{
    private readonly TextBlock wakeIndicator = new() { Text = "Listening for Hey Metiq", Visibility = Visibility.Collapsed };
    private readonly ToggleSwitch wakePreference = new() { Header = "Listen for Hey Metiq" };
    private readonly StackPanel wakePreferences = new() { Spacing = ShellStyle.SectionSpacing };
    private readonly TextBlock wakeHelp = new() { TextWrapping = TextWrapping.Wrap };
    private readonly InfoBar wakeNotice = ShellStyle.Status();
    private bool renderingWake;

    private void WireWakePreference()
    {
        wakePreferences.Children.Add(wakePreference);
        wakePreferences.Children.Add(wakeHelp);
        wakePreferences.Children.Add(wakeNotice);
        wakePreference.Toggled += (_, _) =>
        {
            if (!renderingWake) app.SetWakePreference(wakePreference.IsOn);
        };
    }

    internal void RenderWake()
    {
        renderingWake = true;
        wakePreference.IsOn = app.WakeEnabled;
        wakePreference.IsEnabled = app.WakeEnabled || Spotter.Available && app.HasTray;
        wakeIndicator.Visibility = app.WakeListening ? Visibility.Visible : Visibility.Collapsed;
        var unavailable = app.WakeUnavailable || !app.HasTray;
        wakeHelp.Text = "Uses the microphone on this device. Opens Talk for the selected daemon and pauses when locked.";
        wakeHelp.Visibility = unavailable ? Visibility.Collapsed : Visibility.Visible;
        ShellStyle.Show(wakeNotice, unavailable ?
            "Wake word is unavailable. Check the local detector, microphone permission, and tray icon." : "", InfoBarSeverity.Warning);
        renderingWake = false;
    }

    internal async Task OpenWakeTalk(IOperatorConnection connection)
    {
        Restore();
        var talk = OpenTalk();
        try
        {
            var reply = await connection.CallAsync(DesktopContract.Method.Method_wake,
                new { source = "voice", text = "Desktop wake word" }, lifetime.Token);
            if (reply.At("woken").ValueKind != System.Text.Json.JsonValueKind.True) throw new GatewayException("wake");
        }
        catch (Exception error) when (error is GatewayException or OperationCanceledException)
        {
            if (Context?.Connection == connection) { presentationError = "The daemon did not confirm wake."; Render(); }
        }
        await talk;
    }
}
