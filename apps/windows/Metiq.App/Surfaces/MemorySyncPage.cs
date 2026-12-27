using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Media.Imaging;
using Windows.Graphics.Imaging;
using Windows.Storage.Pickers;
using Windows.Storage.Streams;
using ZXing;
using ZXing.Common;

namespace Metiq.App;

internal sealed class MemorySyncPage : IDisposable
{
    private const string Prefix = "memory.sync.";
    private const string Removal = "The device keeps memory already synced. Revoke signer access in the signer, especially if logout is unconfirmed. Key copies cannot be revoked; rotate the agent key to invalidate them.";
    private readonly DaemonContext daemon;
    private readonly IOperatorConnection connection;
    private readonly CancellationToken lifetime;
    private readonly Func<bool> current;
    private readonly Window window;
    private readonly MemorySyncCeremony ceremony = new();
    private readonly TextBlock status = Text(""), devices = Text(""), progress = Text(""), notice = Text(""), code = Text("");
    private readonly PasswordBox bunker = new() { Header = "Bunker URI" }, invitation = new() { Header = "Key copy invitation" };
    private readonly Button copyUri;
    private readonly PasswordBox passphrase = new() { Header = "Passphrase" };
    private readonly Image qr = new() { Width = 208, Height = 208, HorizontalAlignment = HorizontalAlignment.Center };
    private readonly StackPanel signer = new() { Spacing = 8 }, copy = new() { Spacing = 8 }, compare = new() { Spacing = 8 };
    private readonly Button startCopy, remove, yes, codesMatch;
    private readonly RadioButtons pairingMethod = new() { Header = "1. Choose a pairing method", MaxColumns = 2 };
    private readonly TextBlock stage = Text(""), relayStatus = Text(""), pairingDetails = Text("");
    private readonly Expander relays = new() { Header = "Relay details" }, details = new() { Header = "Pairing details" };
    private bool local, removing, disposed, compared;
    private string? displayedCode;
    private string? rendered;
    internal StackPanel Content { get; } = new() { Spacing = 12, Padding = new Thickness(24), MaxWidth = 680 };
    private bool Current => !disposed && !lifetime.IsCancellationRequested && current();
    private bool Pairing => MemorySyncCeremony.Supported(connection);
    private bool Allows(string method) => connection.Allows(Prefix + method);

    internal MemorySyncPage(DaemonContext daemon, IOperatorConnection connection, CancellationToken lifetime,
        Func<bool> current, Window window)
    {
        this.daemon = daemon; this.connection = connection; this.lifetime = lifetime; this.current = current; this.window = window;
        AutomationProperties.SetName(qr, "Pairing invitation QR code");
        AutomationProperties.SetLiveSetting(progress, AutomationLiveSetting.Polite);
        code.FontSize = 36;
        code.FontWeight = Microsoft.UI.Text.FontWeights.SemiBold;
        stage.FontWeight = Microsoft.UI.Text.FontWeights.SemiBold;
        Content.Children.Add(new TextBlock { Text = "Memory sync", Style = (Style)Application.Current.Resources["TitleTextBlockStyle"] });
        var overview = new StackPanel { Spacing = 12 };
        overview.Children.Add(status);
        relays.Content = relayStatus;
        overview.Children.Add(relays);
        overview.Children.Add(Button("Refresh status and key copies", Refresh));
        Content.Children.Add(new Expander { Header = "Sync status", Content = overview });
        pairingMethod.Items.Add("Connect a signer"); pairingMethod.Items.Add("Copy a key");
        pairingMethod.SelectedIndex = 0;
        Content.Children.Add(pairingMethod);
        signer.Children.Add(bunker);
        signer.Children.Add(Button("Connect signer", () => Start("connect.start", "bunker://", bunker)));
        signer.Children.Add(Button("Show signer QR code", () => Start("connect.start")));
        Content.Children.Add(signer);
        startCopy = Button("Show key copy QR code", () => Start("pair.start"));
        copy.Children.Add(startCopy);
        copy.Children.Add(invitation);
        copy.Children.Add(Button("Read QR image…", Scan));
        copy.Children.Add(Button("Accept key copy", () => Start("pair.accept", "nostrpair://", invitation)));
        Content.Children.Add(copy);
        Content.Children.Add(stage);
        Content.Children.Add(progress);
        Content.Children.Add(qr);
        copyUri = Button("Copy invitation", () =>
        {
            if (Current && ceremony.Invitation is { } invitation)
            {
                var data = new Windows.ApplicationModel.DataTransfer.DataPackage();
                data.SetText(invitation);
                Windows.ApplicationModel.DataTransfer.Clipboard.SetContent(data);
            }
            return Task.CompletedTask;
        });
        Content.Children.Add(copyUri);
        details.Content = pairingDetails;
        Content.Children.Add(details);
        compare.Children.Add(code);
        codesMatch = Button("Codes match", () =>
        {
            if (Current && ceremony.Code is not null)
            {
                compared = true;
                Render();
                passphrase.Focus(FocusState.Programmatic);
            }
            return Task.CompletedTask;
        });
        passphrase.Header = "Passphrase";
        compare.Children.Add(passphrase);
        var decisions = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 12 };
        decisions.Children.Add(Button("Codes do not match", () => Confirm(false)));
        decisions.Children.Add(codesMatch);
        yes = Button("Confirm key copy", () => Confirm(true));
        yes.Style = codesMatch.Style = (Style)Application.Current.Resources["AccentButtonStyle"];
        decisions.Children.Add(yes);
        compare.Children.Add(decisions);
        passphrase.PasswordChanged += (_, _) => yes.IsEnabled = passphrase.Password.Length > 0;
        Content.Children.Add(compare);
        if (Allows("devices.list")) { Content.Children.Add(Text("Key copies")); Content.Children.Add(devices); }
        remove = Button("Disconnect memory sync…", Disconnect);
        if (Allows("disconnect")) { Content.Children.Add(Text(Removal)); Content.Children.Add(remove); }
        var message = new InfoBar { Content = notice, IsClosable = false, Severity = InfoBarSeverity.Informational };
        notice.RegisterPropertyChangedCallback(TextBlock.TextProperty, (_, _) => message.IsOpen = notice.Text.Length > 0);
        Content.Children.Add(message);
        pairingMethod.SelectionChanged += (_, _) => Render();
        daemon.MemorySyncEvent += OnEvent;
        Render();
    }

    private static TextBlock Text(string value) => new() { Text = value, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };
    private static Button Button(string title, Func<Task> click)
    {
        var button = new Button { Content = title };
        button.Click += async (_, _) => await click();
        return button;
    }
    private static Visibility Visible(bool yes) => yes ? Visibility.Visible : Visibility.Collapsed;
    private Task<JsonElement> Call(string method, object? parameters = null) =>
        connection.CallAsync(Prefix + method, parameters ?? new { }, lifetime);
    private static IEnumerable<JsonElement> Rows(JsonElement frame, string key) =>
        frame.ValueKind == JsonValueKind.Object && frame.TryGetProperty(key, out var rows) && rows.ValueKind == JsonValueKind.Array
            ? rows.EnumerateArray().ToArray() : [];

    internal async Task Refresh()
    {
        if (!Current) return;
        try
        {
            if (Allows("status")) await RefreshStatus();
            else { local = false; relayStatus.Text = ""; status.Text = "Replication status is unavailable."; }
        }
        catch (Exception) { if (Current) { local = false; relayStatus.Text = ""; status.Text = "Could not load memory sync status."; } }
        if (!Current) return;
        Render();
        if (!Allows("devices.list")) return;
        try
        {
            var result = await Call("devices.list");
            if (!Current) return;
            var copies = Rows(result, "devices").Select(row => string.Join(" · ",
                new[] { row.String("label"), row.String("id"), row.TryGetProperty("pairedAt", out var at) ? at.ToString() : null }.OfType<string>())).ToArray();
            devices.Text = copies.Length == 0 ? "No key copies recorded." : string.Join("\n", copies);
        }
        catch (Exception) { if (Current) devices.Text = "Could not load key copies."; }
    }

    private async Task RefreshStatus()
    {
        var data = await Call("status");
        if (!Current) return;
        local = data.String("keyHolder") == "local";
        var enabled = data.TryGetProperty("enabled", out var on) && on.ValueKind == JsonValueKind.True;
        var derive = data.TryGetProperty("canDerive", out var has) && has.ValueKind == JsonValueKind.True;
        var lines = new List<string> { "Key holder: " + (data.String("keyHolder") ?? "unknown") };
        if (!enabled || !derive) lines.Add(data.String("reason") ?? (enabled ? "This device is read-only." : "Memory sync is off."));
        if (data.TryGetProperty("incomplete", out var incomplete) && incomplete.ValueKind == JsonValueKind.True)
            lines.Add("Sync history is incomplete.");
        foreach (var key in new[] { "held", "staged", "sealed", "unpublished", "unverified", "signer" })
            if (data.TryGetProperty(key, out var count)) lines.Add(key + ": " + count);
        var relayLines = new List<string>();
        foreach (var relay in Rows(data, "relays"))
        {
            bool Flag(string key) => relay.TryGetProperty(key, out var flag) && flag.ValueKind == JsonValueKind.True;
            relayLines.Add(string.Join(" · ", new[] { relay.String("url"), Flag("connected") ? "Connected" : "Offline",
                Flag("authenticated") ? "Authenticated" : "Not authenticated", Flag("negentropy") ? "Reconciliation available" : null,
                Flag("degraded") ? "Degraded" : null, Flag("incomplete") ? "Incomplete" : null, relay.String("reason") }.OfType<string>()));
        }
        status.Text = string.Join("\n", lines);
        relayStatus.Text = string.Join("\n", relayLines);
    }

    private async Task Start(string method, string? scheme = null, PasswordBox? input = null)
    {
        if (!Current || !Pairing || removing || !Allows(method)) return;
        var value = input?.Password.Trim();
        if (scheme is not null && !(value?.StartsWith(scheme, StringComparison.Ordinal) ?? false))
        { notice.Text = "Enter a " + scheme + " invitation."; return; }
        if (method == "pair.start" && !MemorySyncCeremony.CanOfferKey(connection, local) || !ceremony.Begin(method == "connect.start" ? "connect" : "pair")) return;
        object? parameters = method == "pair.accept" ? new { uri = value } : input is null ? null : new { signerUri = value };
        if (input is not null) input.Password = "";
        notice.Text = ""; Render();
        var operation = ceremony.Operation;
        try
        {
            var result = await Call(method, parameters);
            if (Current && ceremony.Operation == operation) ceremony.Started(result, Approve);
        }
        catch (Exception) { if (Current && ceremony.Active && ceremony.Operation == operation) ceremony.Finish("Could not start. Check the other device before trying again."); }
        if (!Current) return;
        Render();
        if (!ceremony.Active) await Refresh();
    }

    private void OnEvent(IOperatorConnection source, JsonElement payload)
    {
        if (!ReferenceEquals(source, connection)) return;
        void Apply()
        {
            if (!Current) return;
            var active = ceremony.Active;
            ceremony.Receive(payload, Approve);
            Render();
            if (active && !ceremony.Active) _ = Refresh();
        }
        if (Content.DispatcherQueue.HasThreadAccess) Apply();
        else Content.DispatcherQueue.TryEnqueue(Apply);
    }

    private async void Approve(Uri url)
    {
        try { if (!await Windows.System.Launcher.LaunchUriAsync(url) && Current) notice.Text = "Could not open signer approval."; }
        catch (Exception) { if (Current) notice.Text = "Could not open signer approval."; }
    }

    private async Task Confirm(bool matches)
    {
        if (!Current || ceremony.Confirm(matches, passphrase.Password) is not { } request) return;
        var operation = ceremony.Operation;
        passphrase.Password = ""; Render();
        // The terminal push carries the reason (including an unknown outcome).
        try { await Call("pair.confirm", request); }
        catch (Exception)
        {
            if (Current && ceremony.Active && ceremony.Operation == operation) ceremony.Finish("The outcome is unknown. Check the destination before trying again.");
        }
        if (Current) Render();
    }

    private void Render()
    {
        pairingMethod.Visibility = Visible(Pairing && !ceremony.Active);
        signer.Visibility = Visible(Pairing && !ceremony.Active && pairingMethod.SelectedIndex == 0);
        copy.Visibility = Visible(Pairing && !ceremony.Active && pairingMethod.SelectedIndex == 1);
        relays.Visibility = Visible(relayStatus.Text.Length > 0);
        signer.IsHitTestVisible = copy.IsHitTestVisible = !ceremony.Active && !removing;
        foreach (var panel in new[] { signer, copy })
            foreach (var child in panel.Children.OfType<Control>()) child.IsEnabled = !ceremony.Active && !removing;
        startCopy.Visibility = Visible(MemorySyncCeremony.CanOfferKey(connection, local));
        remove.IsEnabled = !ceremony.Active && !removing;
        progress.Text = ceremony.Message;
        stage.Text = ceremony.Active ? (ceremony.Code is null ? "Pairing progress" : compared ? "Enter passphrase" : "Compare codes") : "Pairing result";
        stage.Visibility = progress.Visibility = Visible(progress.Text.Length > 0);
        pairingDetails.Text = string.Join("\n", ceremony.Relays.Concat(ceremony.IgnoredOffers > 0 ? [$"Ignored later offers: {ceremony.IgnoredOffers}"] : []));
        details.Visibility = Visible(pairingDetails.Text.Length > 0);
        compare.Visibility = Visible(ceremony.Code is not null);
        if (displayedCode != ceremony.Code) { compared = false; passphrase.Password = ""; displayedCode = ceremony.Code; }
        codesMatch.Visibility = Visible(!compared);
        yes.Visibility = passphrase.Visibility = Visible(compared);
        code.Text = ceremony.Code ?? ""; yes.IsEnabled = compared && passphrase.Password.Length > 0;
        var next = ceremony.Invitation;
        copyUri.Visibility = Visible(next is not null);
        if (rendered == next) { qr.Visibility = Visible(qr.Source is not null); return; }
        rendered = next; qr.Source = null;
        qr.Visibility = Visibility.Collapsed;
        if (next is not null) _ = DrawQr(next);
    }

    private async Task DrawQr(string value)
    {
        try
        {
            using var stream = new InMemoryRandomAccessStream();
            using var writer = new DataWriter(stream);
            writer.WriteBytes(ConnectionActions.QrPng(value));
            await writer.StoreAsync();
            writer.DetachStream();
            stream.Seek(0);
            var image = new BitmapImage();
            await image.SetSourceAsync(stream);
            if (Current && rendered == value) { qr.Source = image; qr.Visibility = Visibility.Visible; }
        }
        catch (Exception)
        {
            if (Current && rendered == value) notice.Text = "Could not draw the QR code. Use the invitation text instead.";
        }
    }

    private async Task Scan()
    {
        if (!Current || ceremony.Active) return;
        try
        {
            var picker = new FileOpenPicker();
            WinRT.Interop.InitializeWithWindow.Initialize(picker, WinRT.Interop.WindowNative.GetWindowHandle(window));
            foreach (var extension in new[] { ".png", ".jpg", ".jpeg", ".bmp" }) picker.FileTypeFilter.Add(extension);
            var file = await picker.PickSingleFileAsync();
            if (file is null || !Current || ceremony.Active) return;
            using var input = await file.OpenReadAsync();
            var decoder = await BitmapDecoder.CreateAsync(input);
            if ((ulong)decoder.PixelWidth * decoder.PixelHeight > 20_000_000) { notice.Text = "Choose a smaller QR image."; return; }
            var pixels = await decoder.GetPixelDataAsync(BitmapPixelFormat.Bgra8, BitmapAlphaMode.Ignore, new BitmapTransform(),
                ExifOrientationMode.IgnoreExifOrientation, ColorManagementMode.DoNotColorManage);
            var reader = new BarcodeReaderGeneric { AutoRotate = true, Options = new DecodingOptions { PossibleFormats = [BarcodeFormat.QR_CODE] } };
            var result = reader.Decode(pixels.DetachPixelData(), (int)decoder.PixelWidth, (int)decoder.PixelHeight, RGBLuminanceSource.BitmapFormat.BGRA32);
            if (!Current || ceremony.Active) return;
            if (result?.Text.StartsWith("nostrpair://", StringComparison.Ordinal) == true) { invitation.Password = result.Text; notice.Text = "QR invitation loaded."; }
            else notice.Text = "No key copy QR code found in the image.";
        }
        catch (Exception) { if (Current) notice.Text = "Could not read the QR image."; }
    }

    private async Task Disconnect()
    {
        if (!Current || ceremony.Active || removing) return;
        removing = true; Render();
        try
        {
            var dialog = new ContentDialog { XamlRoot = Content.XamlRoot, Title = "Disconnect memory sync?",
                Content = Text(Removal), PrimaryButtonText = "Disconnect", CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close };
            if (await dialog.ShowAsync() != ContentDialogResult.Primary || !Current) return;
            var result = await Call("disconnect");
            if (!Current) return;
            notice.Text = result.String("state") == "disconnected_logout_unconfirmed"
                ? "Sync stopped. Logout was not confirmed. Revoke the session in the signer." : "Memory sync stopped on this daemon.";
            await Refresh();
        }
        catch (Exception) { if (Current) notice.Text = "Could not confirm removal. Check the signer and daemon status."; }
        finally { removing = false; if (Current) Render(); }
    }

    internal void ClearInputs() => passphrase.Password = bunker.Password = invitation.Password = "";

    public void Dispose()
    {
        disposed = true; daemon.MemorySyncEvent -= OnEvent;
        ceremony.Finish(""); ClearInputs(); Render();
    }
}
