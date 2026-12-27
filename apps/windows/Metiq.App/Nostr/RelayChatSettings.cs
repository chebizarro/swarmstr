#if METIQ_EXPERIMENTAL_RELAY_CHAT
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App.Nostr;

internal sealed class RelayChatSettings
{
    private readonly TextBox daemon = new() { Header = "Pinned daemon public key" };
    private readonly TextBox session = new() { Header = "Granted session reference" };
    private readonly TextBox relays = new() { Header = "Approved secure relays (one per line)", AcceptsReturn = true };
    private readonly TextBox input = new() { Header = "Message", AcceptsReturn = true, MaxLength = 4096 };
    private readonly InfoBar status = ShellStyle.Status();
    private readonly StackPanel replies = new() { Spacing = 6 };
    private readonly Button send = new() { Content = "Send", IsEnabled = false };
    private readonly Button connect = new() { Content = "Connect" };
    private readonly Button disconnect = new() { Content = "Disconnect", IsEnabled = false };
    private readonly Dictionary<string, TextBlock> snapshots = new();
    private RelayChat? chat;
    private CancellationTokenSource? opening;
    private Task closing = Task.CompletedTask;
    private bool disposed;
    private int generation;

    internal FrameworkElement View { get; }

    internal RelayChatSettings(SignerVault vault, bool qualification)
    {
        var content = new StackPanel { Spacing = ShellStyle.SectionSpacing };
        if (qualification) relays.Header = "Approved relays (WS allowed on local loopback)";
        var actions = new StackPanel { Orientation = Orientation.Horizontal, Spacing = ShellStyle.SectionSpacing,
            Children = { connect, disconnect } };
        actions.SizeChanged += (_, args) => actions.Orientation = args.NewSize.Width >= 220
            ? Orientation.Horizontal : Orientation.Vertical;
        ShellStyle.Primary(send);
        foreach (var child in new UIElement[] { ShellStyle.Heading("Connection"), daemon, session, relays, actions, status,
                     ShellStyle.Heading("Conversation"), replies, input, send })
            content.Children.Add(child);
        View = ShellStyle.Section("Experimental relay chat", content, "Use a saved signer to chat over approved relays");
        connect.Click += async (_, _) => {
            if (disposed || opening is not null || chat is not null) return;
            var epoch = ++generation;
            string peer = daemon.Text.Trim(), grant = session.Text.Trim(), endpoints = relays.Text;
            connect.IsEnabled = false;
            disconnect.IsEnabled = true;
            ShellStyle.Show(status, "Connecting…");
            using var attempt = new CancellationTokenSource();
            opening = attempt;
            Facade.Signer? signer = null;
            try
            {
                var urls = endpoints.Split(['\r', '\n'], StringSplitOptions.TrimEntries | StringSplitOptions.RemoveEmptyEntries)
                    .Select(item => new Uri(item, UriKind.Absolute)).ToArray();
                signer = await Task.Run(() => SignerBinding.Open(vault, attempt.Token), attempt.Token);
                var identity = await Task.Run(() => SignerBinding.Identity(signer), attempt.Token);
                if (disposed || generation != epoch) return;
                chat = new(identity, peer, grant, urls, signer, change => {
                    _ = View.DispatcherQueue.TryEnqueue(() => { if (!disposed && generation == epoch) Render(change); });
                }, loopback: qualification && urls.All(url => url.Scheme == "ws" && url.IsLoopback));
                signer = null; // The adapter retires the native handle after all calls drain.
            }
            catch (OperationCanceledException) when (attempt.IsCancellationRequested) { }
            catch (Exception error) when (error is IOException or InvalidDataException or UnauthorizedAccessException or
                System.Security.Cryptography.CryptographicException or ArgumentException or FormatException or InvalidOperationException or
                DllNotFoundException or EntryPointNotFoundException or BadImageFormatException or NotSupportedException)
            {
                if (!disposed && epoch == generation) ShellStyle.Show(status, "Could not open relay chat. Check the saved signer and relay settings.", InfoBarSeverity.Error);
            }
            finally
            {
                if (signer is not null) await Task.Run(signer.Dispose);
                opening = null;
                if (!disposed && chat is null) { connect.IsEnabled = true; disconnect.IsEnabled = false; }
            }
        };
        disconnect.Click += async (_, _) => await StopAsync();
        send.Click += async (_, _) => {
            var active = chat;
            if (active is null) return;
            send.IsEnabled = false;
            try
            {
                await active.SendAsync(input.Text);
                if (chat == active) input.Text = "";
            }
            catch (Exception error) when (error is IOException or InvalidDataException or InvalidOperationException or OperationCanceledException or System.Text.Json.JsonException)
            {
                if (chat == active) ShellStyle.Show(status, "Message not sent.", InfoBarSeverity.Error);
            }
            finally { if (chat == active) send.IsEnabled = ready; }
        };
    }

    private bool ready;
    private void Render(ChatUpdate change)
    {
        switch (change.Kind)
        {
            case "ready": ready = send.IsEnabled = true; ShellStyle.Show(status, "Connected — receiving history"); break;
            case "live": ShellStyle.Show(status, "Connected — live", InfoBarSeverity.Success); break;
            case "closed": ready = send.IsEnabled = false; ShellStyle.Show(status, "The relay closed the subscription.", InfoBarSeverity.Warning); break;
            case "disconnected": ready = send.IsEnabled = false; ShellStyle.Show(status, "Disconnected — incomplete replies are unconfirmed.", InfoBarSeverity.Warning); break;
            case "stopped": ready = send.IsEnabled = false; ShellStyle.Show(status, "Relay chat stopped."); break;
            case "unavailable": ready = send.IsEnabled = false; break;
            case "publication":
                if (change.Message is not { } message || !snapshots.ContainsKey(message))
                    ShellStyle.Show(status, change.Accepted == true ? "Relay accepted the message. Waiting for a verified reply." : "Relay delivery not confirmed.",
                        change.Accepted == true ? InfoBarSeverity.Informational : InfoBarSeverity.Warning);
                break;
            case "run" when change.Run is { } run:
                if (!snapshots.TryGetValue(run.Message, out var line))
                {
                    snapshots.Add(run.Message, line = new TextBlock { TextWrapping = TextWrapping.Wrap });
                    replies.Children.Add(line);
                }
                line.Text = run.Text.Length == 0 ? run.State : run.Text;
                ShellStyle.Show(status, run.Terminal ? $"Verified reply: {run.State}." : "Receiving a verified reply…");
                break;
        }
    }

    internal Task StopAsync()
    {
        generation++;
        opening?.Cancel();
        if (chat is not { } active) return closing;
        chat = null;
        ready = send.IsEnabled = disconnect.IsEnabled = false;
        snapshots.Clear();
        replies.Children.Clear();
        input.Text = "";
        return closing = CloseAsync(active);
    }

    private async Task CloseAsync(RelayChat active)
    {
        try { await active.DisposeAsync(); }
        finally { if (!disposed) { connect.IsEnabled = true; ShellStyle.Show(status, "Disconnected."); } }
    }

    internal void Dispose()
    {
        disposed = true;
        _ = StopAsync();
    }
}
#endif
