using Metiq.App.Gateway;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.Storage.Streams;
using Windows.Media.Core;
using Windows.Media.Playback;
using Windows.System;

namespace Metiq.App;

internal sealed partial class Shell
{
    private readonly Button chatTalk = new() { Content = "Talk…" };
    private readonly MenuFlyoutItem readAloud = new() { Text = "Read Aloud" };
    private MediaPlayer? readAloudPlayer;
    private static readonly DesktopContract.FeatureRule SpeechRule =
        DesktopContract.Features[DesktopContract.Feature.Feature_talk_speak];

    private void WireVoice()
    {
        chatTalk.Click += async (_, _) => await OpenTalk();
        var menu = new MenuFlyout();
        menu.Items.Add(readAloud);
        transcript.ContextFlyout = menu;
        menu.Opening += (_, _) => readAloud.IsEnabled = transcript.SelectedItem is TimelineRow &&
            Management.Availability(Context?.Connection, "talk.speak", SpeechRule) == ManagementAvailability.Available;
        readAloud.Click += async (_, _) =>
        {
            if (Context is not { } context || transcript.SelectedItem is not TimelineRow row) return;
            try
            {
                await using var peer = await context.OpenTalkConnection(lifetime.Token);
                if (Management.Availability(peer, "talk.speak", SpeechRule) != ManagementAvailability.Available) return;
                var reply = await peer.CallAsync("talk.speak", new { text = row.Text, inlineOnly = true }, lifetime.Token);
                if (Context != context || reply.String("audioBase64") is not { } audio || reply.String("mimeType") is not { } type) return;
                var stream = new InMemoryRandomAccessStream();
                using (var writer = new DataWriter(stream))
                {
                    writer.WriteBytes(Convert.FromBase64String(audio));
                    await writer.StoreAsync();
                    writer.DetachStream();
                }
                stream.Seek(0);
                readAloudPlayer?.Dispose();
                var player = readAloudPlayer = new MediaPlayer { Source = MediaSource.CreateFromStream(stream, type) };
                player.MediaEnded += (_, _) => stream.Dispose();
                player.MediaFailed += (_, _) => stream.Dispose();
                player.Play();
            }
            catch (Exception ex) when (ex is GatewayException or FormatException or OperationCanceledException)
            { presentationError = "Read Aloud is unavailable."; Render(); }
        };
    }

    internal async Task OpenTalk()
    {
        if (entryDialog is not null || app.ActiveTalkToggle is not null || Context is not { } context || !TalkRelay.Available(context.Connection)) return;
        var generation = context.Generation;
        var message = new TextBlock { TextWrapping = TextWrapping.Wrap,
            Text = "Talk uses your microphone and sends audio to this daemon during turns. Metiq does not save recordings." };
        var mode = new ComboBox { Header = "Talk mode", ItemsSource = new[] { "Voice conversation", "Transcription" }, SelectedIndex = 0 };
        var start = new Button { Content = "Start Talk" };
        var turn = new Button { Content = "Start Turn", IsEnabled = false };
        var interrupt = new Button { Content = "Interrupt", IsEnabled = false };
        var privacy = new HyperlinkButton { Content = "Microphone Settings", NavigateUri = new Uri("ms-settings:privacy-microphone") };
        var panel = new StackPanel { Spacing = 8, Children = { message, mode, start, turn, interrupt, privacy } };
        var dialog = new ContentDialog { Title = "Talk", XamlRoot = navigation.XamlRoot, Content = panel, CloseButtonText = "End Talk" };
        using var dialogLife = CancellationTokenSource.CreateLinkedTokenSource(lifetime.Token);
        CancellationTokenSource? session = null;
        AudioEngine? device = null;
        TalkRelay? relay = null;
        Task? driver = null;
        Task? send = null;
        Task? monitorTask = null;
        CancellationTokenSource? monitor = null;
        bool pressed = false, busy = false;
        var toggle = new TalkHotkey();

        async Task SetPressed(bool value)
        {
            pressed = value;
            if (busy || device is null || relay is null || session is null || value == (send is not null)) return;
            var cancel = session.Token;
            busy = true;
            try
            {
                if (value)
                {
                    StopMonitor();
                    await relay.Interrupt(cancel);
                    await relay.StartTurn(cancel);
                    var buffers = device.StartCapture();
                    turn.Content = "End Turn";
                    send = Send(buffers, relay, session);
                }
                else
                {
                    device.StopCapture();
                    await send!;
                    send = null;
                    await relay.EndTurn(cancel);
                    turn.Content = "Start Turn";
                }
            }
            catch (Exception) { session?.Cancel(); }
            finally { busy = false; }
            if (!cancel.IsCancellationRequested && pressed != (send is not null)) await SetPressed(pressed);
        }

        static async Task Send(System.Threading.Channels.ChannelReader<byte[]> buffers, TalkRelay sessionRelay, CancellationTokenSource sessionLife)
        {
            try { await foreach (var chunk in buffers.ReadAllAsync(sessionLife.Token)) await sessionRelay.Send(chunk, sessionLife.Token); }
            catch (Exception) { if (!sessionLife.IsCancellationRequested) sessionLife.Cancel(); }
        }

        void StopMonitor()
        {
            if (monitor is not { } listening) return;
            monitor = null;
            listening.Cancel();
            device?.StopCapture();
        }

        async Task WatchSpeech(AudioEngine engine, TalkRelay sessionRelay, TalkFormat format,
            double sensitivity, CancellationTokenSource run)
        {
            using var listening = CancellationTokenSource.CreateLinkedTokenSource(run.Token);
            monitor = listening;
            var vad = new TalkVAD();
            try
            {
                var frames = engine.StartCapture();
                await foreach (var frame in frames.ReadAllAsync(listening.Token))
                {
                    if (listening.IsCancellationRequested || !engine.HasPlayback) break;
                    if (!sessionRelay.DetectSpeech(vad, frame, format, sensitivity)) continue;
                    StopMonitor(); // this microphone stream is never passed to Send
                    busy = true;
                    try { await sessionRelay.Interrupt(run.Token); }
                    finally { busy = false; }
                    if (pressed && !run.IsCancellationRequested) await SetPressed(true);
                    break;
                }
            }
            catch (OperationCanceledException) when (listening.IsCancellationRequested) { }
            catch (Exception) { if (!run.IsCancellationRequested) run.Cancel(); }
            finally { if (monitor == listening) StopMonitor(); }
        }

        async Task Run(bool transcription)
        {
            using var run = CancellationTokenSource.CreateLinkedTokenSource(dialogLife.Token);
            session = run;
            start.IsEnabled = false;
            using var engine = new AudioEngine();
            IOperatorConnection? owner = null;
            try
            {
                var peer = owner = await context.OpenTalkConnection(run.Token);
                if (!TalkRelay.Available(peer)) throw new GatewayException("unsupported");
                var config = await peer.CallAsync("talk.config", new { }, run.Token);
                var setting = config.At("config").At("talk").At("barge_in_sensitivity");
                double sensitivity = setting.ValueKind == System.Text.Json.JsonValueKind.Number &&
                    setting.TryGetDouble(out double configured) ? configured : 0.5;
                await peer.SubscribeAsync(TalkRelay.Events, run.Token);
                var reply = await peer.CallAsync("talk.session.create",
                    new { mode = transcription ? "transcription" : "realtime" }, run.Token);
                if (reply.String("sessionId") is not { Length: > 0 } id) throw new GatewayException("protocol");
                var format = TalkFormat.Parse(reply.At("inputAudio"))!.Value;
                await engine.Open(format, TalkFormat.Parse(reply.At("outputAudio"), true));
                run.Token.ThrowIfCancellationRequested();
                device = engine;
                relay = new TalkRelay(peer, engine, id);
                turn.IsEnabled = interrupt.IsEnabled = true;
                message.Text = "Talk is ready. Hold F8 to speak.";
                await foreach (var item in peer.Events.ReadAllAsync(run.Token))
                {
                    if (!relay.Handle(item)) break;
                    if (item.Name == "talk.session.audio" && engine.HasPlayback && send is null &&
                        !busy && !relay.OutputCancelled && monitor is null && (monitorTask is null || monitorTask.IsCompleted))
                        monitorTask = WatchSpeech(engine, relay, format, sensitivity, run);
                    if (item.Name == "talk.session.transcript" && item.Payload.String("sessionId") == id)
                        message.Text = item.Payload.String("text") ?? "";
                }
            }
            catch (Exception) { }
            finally
            {
                run.Cancel();
                StopMonitor();
                engine.StopCapture();
                if (monitorTask is { } observer) await observer;
                monitorTask = null;
                if (send is { } writer) await writer;
                if (owner is not null) await owner.DisposeAsync();
                send = null;
                device = null;
                relay = null;
                session = null;
                pressed = false;
                toggle.Reset();
                turn.IsEnabled = interrupt.IsEnabled = false;
                turn.Content = "Start Turn";
                start.IsEnabled = true;
                message.Text = "Talk ended or is unavailable. Check microphone permissions or start Talk again.";
            }
        }

        start.Click += (_, _) => driver = Run(mode.SelectedIndex == 1);
        turn.Click += async (_, _) =>
        {
            toggle.Reset();
            await SetPressed(!pressed);
        };
        interrupt.Click += async (_, _) =>
        {
            if (busy || relay is null || session is null) return;
            busy = true;
            StopMonitor();
            try { await relay.Interrupt(session.Token); }
            catch (Exception) { session?.Cancel(); }
            finally { busy = false; }
            if (pressed && session is { IsCancellationRequested: false }) await SetPressed(true);
        };
        dialog.KeyDown += async (_, args) =>
        {
            if (args.Key != VirtualKey.F8) return;
            args.Handled = true;
            if (!pressed && !toggle.Held) await SetPressed(true);
        };
        dialog.KeyUp += async (_, args) =>
        {
            if (args.Key != VirtualKey.F8) return;
            args.Handled = true;
            if (!toggle.Held) await SetPressed(false);
        };
        void Changed()
        {
            if (Context != context || context.Generation != generation || context.Status != "ready") dialog.Hide();
        }
        async void WindowActivation(object sender, WindowActivatedEventArgs args)
        {
            if (!toggle.Held && args.WindowActivationState == WindowActivationState.Deactivated) await SetPressed(false);
        }
        app.ActiveTalkToggle = () => device is null ? Task.CompletedTask : toggle.Press(pressed, SetPressed);
        app.RefreshWakeTarget();
        Window.Activated += WindowActivation;
        context.Changed += Changed;
        try { await ShowEntryDialog(dialog); }
        finally
        {
            context.Changed -= Changed;
            Window.Activated -= WindowActivation;
            dialogLife.Cancel();
            if (driver is not null) await driver;
            app.ActiveTalkToggle = null;
            app.RefreshWakeTarget();
        }
    }
}
