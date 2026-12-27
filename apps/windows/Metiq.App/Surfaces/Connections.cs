using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;

using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Media.Imaging;
using Windows.Storage.Streams;

namespace Metiq.App;

internal sealed class ConnectionsSurface
{
    public StackPanel View { get; } = new() { Spacing = 8, Visibility = Visibility.Collapsed };
    private readonly StackPanel rows = new() { Spacing = 8 };
    private readonly TextBlock feedback = new() { TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };
    private readonly Image qr = new() { MaxWidth = 360, HorizontalAlignment = HorizontalAlignment.Left };
    private readonly TextBox account = new() { Header = "Account ID" }, phone = new() { Header = "Phone number" },
        group = new() { Header = "NIP-29 group address" };
    private readonly HashSet<string> denied = new();
    private readonly CancellationToken lifetime;
    private DaemonContext? context;
    private long generation, presentation;
    private bool busy;
    private ContentDialog? confirmation;

    public ConnectionsSurface(CancellationToken lifetime)
    {
        this.lifetime = lifetime;
        AutomationProperties.SetName(qr, "WhatsApp linking QR code");
        AutomationProperties.SetLiveSetting(feedback, AutomationLiveSetting.Polite);
        AddLocalService();
        View.Children.Add(feedback);
        View.Children.Add(qr);
        View.Children.Add(rows);
    }

    private void AddLocalService()
    {
        var service = new StackPanel { Spacing = ShellStyle.SectionSpacing };
        service.Children.Add(ShellStyle.Heading("Local Metiq service"));
        service.Children.Add(new TextBlock
        {
            Text = "Manages the service for this OS account, not the selected connection. Uninstall keeps local data.",
            TextWrapping = TextWrapping.Wrap
        });
        var status = new TextBlock { Text = "Supervisor status: Not checked", TextWrapping = TextWrapping.Wrap };
        AutomationProperties.SetLiveSetting(status, AutomationLiveSetting.Polite);
        service.Children.Add(status);
        var operations = Enum.GetValues<ServiceController.Operation>();
        var actions = new ComboBox
        {
            Header = "Service Action", ItemsSource = operations.Select(op => op == ServiceController.Operation.Status
                ? "Check Status" : op.ToString()).ToArray(), SelectedIndex = 0
        };
        var run = new Button { Content = "Run Service Action" };
        bool known = false;
        bool working = false;
        void UpdateRun() => run.IsEnabled = !working && actions.SelectedIndex >= 0 && (known || actions.SelectedIndex == 0);
        actions.SelectionChanged += (_, _) => UpdateRun();
        run.Click += async (_, _) =>
        {
            if (!run.IsEnabled || lifetime.IsCancellationRequested) return;
            var operation = operations[actions.SelectedIndex];
            working = true;
            actions.IsEnabled = false;
            UpdateRun();
            status.Text = "Service action in progress…";
            try
            {
                var result = await ServiceController.Local.CallAsync(operation, lifetime);
                known = result.State is not null;
                status.Text = "Supervisor status: " + result.Message;
            }
            finally
            {
                working = false;
                actions.SelectedIndex = 0;
                actions.IsEnabled = true;
                UpdateRun();
            }
        };
        service.Children.Add(actions);
        service.Children.Add(run);
        View.Children.Add(ShellStyle.Card(service));
    }

    public void Show(DaemonContext? owner, bool visible)
    {
        var revision = owner?.Generation ?? -1;
        if (!visible || owner != context || revision != generation)
        {
            presentation++;
            confirmation?.Hide();
            feedback.Text = "";
            qr.Source = null;
            account.Text = phone.Text = group.Text = "";
            denied.Clear();
            busy = false;
        }
        context = visible ? owner : null;
        generation = revision;
        View.Visibility = visible ? Visibility.Visible : Visibility.Collapsed;
        if (visible) Render();
    }

    private bool Allows(string feature, string method) => context is { Status: "ready", Connection: { } c } &&
        c.AllowsConnectionFeature(feature) && c.Allows(method) && !denied.Contains(method);

    private static IEnumerable<JsonElement> Items(JsonElement snapshot, string field) =>
        snapshot.TryObjectProperty(field, out var items) && items.ValueKind == JsonValueKind.Array
            ? items.EnumerateArray() : [];

    private void Text(string value, bool heading = false) => rows.Children.Add(heading ? ShellStyle.Heading(value) : new TextBlock
    {
        Text = value, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true
    });

    private void SnapshotStatus(string method)
    {
        if (context?.ConnectionError(method) is { } error) Text(error);
        else if (context?.ConnectionSnapshot(method).ValueKind is null or JsonValueKind.Undefined) Text("No current snapshot.");
    }

    private void Action(string title, string feature, string method, Func<object?> parameters,
        string? refresh = null, bool output = false)
    {
        var allowed = Allows(feature, method);
        var button = new Button { Content = allowed ? title : title + " (Unavailable)", IsEnabled = allowed && !busy };
        var owner = context;
        var origin = generation;
        var shown = presentation;
        button.Click += async (_, _) =>
        {
            if (owner is null || owner != context || origin != generation || shown != presentation || busy || !Allows(feature, method)) return;
            var args = parameters();
            if (args is null) { feedback.Text = "Fill in the required fields."; return; }
            bool confirmed = false;
            if (ConnectionActions.Destructive(method))
            {
                if (confirmation is not null || View.XamlRoot is null) return;
                var dialog = new ContentDialog
                {
                    XamlRoot = View.XamlRoot, Title = title, Content = "This action can interrupt access or remove credentials.",
                    PrimaryButtonText = title, CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close
                };
                confirmation = dialog;
                try { confirmed = await dialog.ShowAsync() == ContentDialogResult.Primary; }
                finally { confirmation = null; }
                if (!confirmed) return;
            }
            if (owner != context || origin != generation || shown != presentation || busy || lifetime.IsCancellationRequested || !Allows(feature, method)) return;
            busy = true;
            feedback.Text = "";
            qr.Source = null;
            try
            {
                var response = await owner.ConnectionActionAsync(origin, feature, method, args, confirmed, refresh, lifetime);
                if (owner != context || origin != generation || shown != presentation) return;
                if (output)
                {
                    var value = ConnectionActions.LinkValue(response, method);
                    if (method == "whatsappweb.auth_qr")
                    {
                        using var stream = new InMemoryRandomAccessStream();
                        using var writer = new DataWriter(stream);
                        writer.WriteBytes(ConnectionActions.QrPng(value));
                        await writer.StoreAsync();
                        writer.DetachStream();
                        stream.Seek(0);
                        var image = new BitmapImage();
                        await image.SetSourceAsync(stream);
                        if (owner == context && origin == generation && shown == presentation) qr.Source = image;
                    }
                    else feedback.Text = "Use this value only with the intended device: " + value;
                }
                else feedback.Text = "Action completed.";
            }
            catch (OperationCanceledException) when (lifetime.IsCancellationRequested) { }
            catch (GatewayException error)
            {
                if (owner != context || origin != generation || shown != presentation) return;
                if (error.IsPermissionDenial) denied.Add(method);
                feedback.Text = error.IsPermissionDenial ? "The daemon denied this action." :
                    "Action not confirmed. It was not retried.";
            }
            catch (Exception error) when (error is ArgumentException or InvalidOperationException or System.Runtime.InteropServices.COMException)
            {
                if (owner == context && origin == generation && shown == presentation) feedback.Text = "The linking value could not be displayed.";
            }
            finally
            {
                if (owner == context && origin == generation && shown == presentation) { busy = false; Render(); }
            }
        };
        rows.Children.Add(button);
    }

    private void Render()
    {
        rows.Children.Clear();
        const string status = "channels.status", list = "channels.list", control = "channels-control";
        Text("Channels", true);
        SnapshotStatus(status);
        var snapshot = context?.ConnectionSnapshot(status) ?? default;
        foreach (var row in Items(snapshot, "channels").Concat(Items(snapshot, "channel_accounts")))
        {
            if (row.Text("channel") is not { } channel) continue;
            var id = row.Text("account_id");
            var summary = row.Text("health") switch
            {
                "auth_failed" => "Authentication required",
                "connecting" => "Connecting",
                "disconnected" => "Disconnected",
                "connected" => "Connected",
                _ => row.Text("state") ?? row.Text("status")
            };
            Text(string.Join(" · ", new[] { channel, id, summary }.OfType<string>()));
            if (id is not null)
            {
                Action("Start", control, "channels.start", () => new { channel, account_id = id }, status);
                Action("Stop", control, "channels.stop", () => new { channel, account_id = id }, status);
            }
            else if (channel == "nostr") Action("Log Out", control, "channels.logout", () => new { channel }, status);
        }
        foreach (var row in Items(context?.ConnectionSnapshot(list) ?? default, "channels"))
        {
            if (row.Text("type") != "nip29-group" || row.Text("id") is not { } id) continue;
            Text(id);
            Action("Leave Group", control, "channels.leave", () => new { channel_id = id }, list);
        }
        rows.Children.Add(group);
        Action("Join Group", control, "channels.join", () => group.Text.Trim() is { Length: > 0 } address
            ? new { type = "nip29-group", group_address = address } : null, list);

        Text("WhatsApp Linked Device", true);
        rows.Children.Add(account);
        rows.Children.Add(phone);
        object? Account() => account.Text.Trim() is { Length: > 0 } id ? new { account_id = id } : null;
        Action("Show QR Code", "whatsapp-link", "whatsappweb.auth_qr", Account, output: true);
        Action("Request Pairing Code", "whatsapp-link", "whatsappweb.auth_pair_code",
            () => account.Text.Trim() is { Length: > 0 } id && phone.Text.Trim() is { Length: > 0 } number
                ? new { account_id = id, phone_number = number } : null, output: true);
        Action("Log Out WhatsApp", "whatsapp-link", "whatsappweb.logout", Account, status);

        Text("Sender Requests", true);
        const string senders = "channels.pairing.list";
        SnapshotStatus(senders);
        foreach (var row in Items(context?.ConnectionSnapshot(senders) ?? default, "requests"))
        {
            if (row.Text("request_id") is not { } request || row.Text("channel") is not { } channel ||
                row.Text("account_id") is not { } id) continue;
            Text(row.Text("sender_id") ?? request);
            var args = new { channel, account_id = id, request_id = request };
            Action("Approve Sender", "sender-pairing", "channels.pairing.approve", () => args, senders);
            Action("Dismiss Sender", "sender-pairing", "channels.pairing.dismiss", () => args, senders);
        }
        Pairing(true);
        Pairing(false);
    }

    private void Pairing(bool device)
    {
        Text(device ? "Devices" : "Nodes", true);
        var kind = device ? "device" : "node";
        var feature = kind + "-management";
        var list = kind + ".pair.list";
        var snapshot = context?.ConnectionSnapshot(list) ?? default;
        SnapshotStatus(list);
        if (device) Action("Create Read-Only Setup Code", "device-pair-code", "device.pair.code",
            () => new { scopes = new[] { "operator.read" } }, output: true);
        foreach (var row in Items(snapshot, "pending"))
        {
            if (row.Text("request_id") is not { } request) continue;
            Text(row.Text("label") ?? row.Text("display_name") ?? request);
            var args = new { request_id = request };
            Action("Approve", feature, kind + ".pair.approve", () => args, list);
            Action("Reject", feature, kind + ".pair.reject", () => args, list);
        }
        foreach (var row in Items(snapshot, "paired"))
        {
            var key = kind + "_id";
            if (row.Text(key) is not { } id) continue;
            Text(row.Text(device ? "label" : "display_name") ?? id);
            var name = new TextBox { Header = "New name" };
            rows.Children.Add(name);
            Action("Rename", feature, device ? "device.pair.rename" : "node.rename",
                () => name.Text.Trim() is { Length: > 0 } value
                    ? new Dictionary<string, string> { [key] = id, [device ? "label" : "name"] = value } : null, list);
            Action(device ? "Remove Device" : "Remove Node and Revoke Access", feature, kind + ".pair.remove",
                () => new Dictionary<string, string> { [key] = id }, list);
            if (!device) continue;
            foreach (var token in Items(row, "tokens"))
            {
                if (token.Text("role") is not { } role) continue;
                Text("Token role: " + role);
                var args = new { device_id = id, role };
                Action("Rotate Token", feature, "device.token.rotate", () => args, list, output: true);
                Action("Revoke Token", feature, "device.token.revoke", () => args, list);
            }
        }
    }
}
