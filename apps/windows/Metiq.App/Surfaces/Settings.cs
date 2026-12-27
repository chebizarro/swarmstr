using System.Globalization;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class SettingsPage(DaemonContext? owner, string desktopRoot) : IDisposable
{
    private readonly Nostr.SignerSettings signer = new(desktopRoot);
    private readonly IOperatorConnection? connection = owner?.Status == "ready" ? owner.Connection : null;
    private readonly long generation = owner?.Generation ?? 0;
    private readonly CancellationTokenSource lifetime = new();
    private readonly SettingsDraft draft = new();
    private readonly InfoBar status = ShellStyle.Status();
    private readonly StackPanel fields = new() { Spacing = 8 };
    private readonly StackPanel merge = new() { Spacing = 8 };
    private readonly StackPanel secrets = new() { Spacing = 8 };
    private readonly TextBox name = new() { Header = "Credential name" };
    private readonly PasswordBox password = new() { Header = "New credential value", PasswordRevealMode = PasswordRevealMode.Hidden };
    private readonly HashSet<string> malformed = [];
    private readonly Dictionary<string, bool> choices = [];
    private readonly Button save = new() { Content = "Save settings" };
    private readonly Button restart = new() { Content = "Restart daemon…" };
    private SettingsField[] schema = [];
    private Dictionary<string, string[]> stored = new(StringComparer.Ordinal);
    private HashSet<string> otherNames = new(StringComparer.Ordinal);
    private bool credentialsLoaded;
    private long revision = -1;
    private bool busy, disposed;
    private ContentDialog? dialog;
    private readonly StackPanel panel = new() { Spacing = 12 };
    internal FrameworkElement Content => panel;
    private bool Offline => connection is null && owner?.Storage?.Enabled == true;
    private bool Current => !disposed && Matches(owner) && (connection != null || Offline);
    private bool CanEdit => Offline || Allows(SettingsOperation.Patch);
    private JsonElement cachedSchema;
    private DesktopPendingEdits.Edit? pending;
    private long pendingRevision = -1;
    internal bool Matches(DaemonContext? context) => context == owner && generation == (context?.Generation ?? 0) &&
        connection == (context?.Status == "ready" ? context.Connection : null);
    private bool Allows(SettingsOperation op) => SettingsContract.Availability(connection, op) == ManagementAvailability.Available;
    private static TextBlock Text(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap };
    private static Button Button(string text, Action action)
    {
        var button = new Button { Content = text };
        button.Click += (_, _) => action();
        return button;
    }

    internal void Start()
    {
        panel.Children.Add(status);
        var daemon = new StackPanel { Spacing = ShellStyle.SectionSpacing };
        panel.Children.Add(ShellStyle.Section("Daemon configuration", daemon, "Providers, models and runtime settings"));
        panel.Children.Add(signer.View);
#if METIQ_EXPERIMENTAL_RELAY_CHAT
        panel.Children.Add(signer.RelayChatView);
#endif
        if (!Offline && !Allows(SettingsOperation.Read))
        {
            var message = connection == null ? "Connect to a daemon to edit settings." :
                SettingsContract.Availability(connection, SettingsOperation.Read) == ManagementAvailability.Denied ?
                "Permission denied." : "Settings unavailable on this daemon.";
            var notice = ShellStyle.Status();
            daemon.Children.Add(notice);
            ShellStyle.Show(notice, message, InfoBarSeverity.Warning);
            return;
        }
        if (Allows(SettingsOperation.List))
            panel.Children.Insert(2, ShellStyle.Section("Stored credentials", secrets, "Store or associate credentials on this daemon"));
        daemon.Children.Add(Button("Refresh settings", () => Run(LoadAsync)));
        foreach (var element in new UIElement[] { fields, merge, save }) daemon.Children.Add(element);
        panel.Children.Insert(1, restart);
        ShellStyle.Primary(save);
        save.Visibility = CanEdit ? Visibility.Visible : Visibility.Collapsed;
        if (owner?.Storage?.Enabled == true) save.Content = "Save Pending Settings";
        save.Click += (_, _) => Run(SaveAsync);
        restart.Click += (_, _) => Run(RestartAsync);
        Run(LoadAsync);
    }

    internal void Update()
    {
        if (Current && !busy && (pendingRevision != owner!.PendingEditRevision || revision != owner.ConfigRevision)) Run(LoadAsync);
        Buttons();
    }

    private async void Run(Func<Task> operation)
    {
        if (busy || !Current) return;
        busy = true;
        ShellStyle.Show(status, "Working…");
        Buttons();
        try
        {
            await operation();
            while (Current && revision != owner!.ConfigRevision) await LoadAsync();
        }
        catch (Exception error) when (error is GatewayException or InvalidOperationException or JsonException or OperationCanceledException or IOException or KeyNotFoundException or FormatException or ArgumentException or Microsoft.Data.Sqlite.SqliteException)
        {
            if (Current) ShellStyle.Show(status, ErrorText(error, connection?.PairedDeviceId), InfoBarSeverity.Error);
        }
        finally { busy = false; if (Current) Buttons(); }
    }

    private static string ErrorText(Exception error, string? pairedDeviceId) => error is GatewayException gateway &&
        SettingsContract.DeviceAuthorizationHint(gateway, pairedDeviceId) is { } hint ? hint :
        error is GatewayException { IsPermissionDenial: true } or GatewayException { Code: "denied" }
            ? "The daemon denied access." : "The operation failed or could not be confirmed.";

    private async Task<JsonElement> Call(SettingsOperation op, object? args = null)
    {
        if (!Current || connection is null) throw new GatewayException("closed");
        var reply = await SettingsContract.CallAsync(connection!, op, args ?? new { }, lifetime.Token);
        if (!Current) throw new GatewayException("closed");
        return reply;
    }

    private async Task LoadAsync()
    {
        var observed = owner!.ConfigRevision;
        var storage = owner.Storage;
        var rawSchema = Offline ? await storage!.ReadEditorSnapshotAsync(DesktopSnapshotKind.ConfigSchema) : await Call(SettingsOperation.Schema);
        var rawValues = Offline ? await storage!.ReadEditorSnapshotAsync(DesktopSnapshotKind.Config) : await Call(SettingsOperation.Read);
        revision = observed;
        pendingRevision = owner.PendingEditRevision;
        if (!Current) return;
        if (rawSchema.ValueKind == JsonValueKind.Undefined || rawValues.ValueKind == JsonValueKind.Undefined)
        {
            ShellStyle.Show(status, "Connect to a daemon to load settings for offline editing.", InfoBarSeverity.Warning);
            return;
        }
        schema = SettingsSnapshot.Schema(rawSchema);
        var snapshot = SettingsSnapshot.Read(rawValues, schema);
        var paths = schema.Where(field => !field.Sensitive).Select(field => field.Path).ToHashSet();
        cachedSchema = JsonSerializer.SerializeToElement(new { schemaVersion = 1, fields = rawSchema.GetProperty("fields").EnumerateArray()
            .Where(field => paths.Contains(field.String("path") ?? "")).ToArray() });
        if (storage?.Enabled == true && connection?.PairedDeviceId is { } device)
        {
            await storage.SaveProjectionAsync(device, DesktopSnapshotKind.ConfigSchema, "", cachedSchema, lifetime.Token);
            await storage.SaveProjectionAsync(device, DesktopSnapshotKind.Config, "", JsonSerializer.SerializeToElement(new {
                baseHash = snapshot.Hash, values = snapshot.Values.Where(pair => paths.Contains(pair.Key)).ToDictionary()
            }), lifetime.Token);
        }
        pending = storage?.PendingDevice is { } cachedDevice ? await storage.UsePendingEditsAsync(cachedDevice, edits =>
            edits.List().FirstOrDefault(row => row.Target == DesktopPendingEdits.Target.Config && row.State != "applied")) : null;
        if (!Current) return;
        var safe = schema.Where(f => f.Editable && !f.Sensitive).Select(f => f.Path).ToHashSet();
        var removed = draft.Changes.Keys.Where(path => !safe.Contains(path)).ToArray();
        foreach (var path in removed) draft.Changes.Remove(path);
        draft.Receive(snapshot);
        revision = observed;
        RenderFields();
        if (Allows(SettingsOperation.List))
        {
            try { await LoadSecretsAsync(); }
            catch (GatewayException error) { if (Current) { credentialsLoaded = false; ShellStyle.Show(status, ErrorText(error, connection?.PairedDeviceId), InfoBarSeverity.Error); } return; }
        }
        ShellStyle.Show(status, removed.Length > 0 ? "Some fields are no longer editable. Those changes were removed." :
            schema.Length == 0 ? "No settings available." : Offline ? "Saved Settings / Offline. Edits are held for review." : "",
            removed.Length > 0 ? InfoBarSeverity.Warning : InfoBarSeverity.Informational);
    }

    private static string Display(JsonElement value) => value.ValueKind switch
    {
        JsonValueKind.String => value.GetString()!, JsonValueKind.Array => string.Join('\n', value.EnumerateArray().Where(item => item.ValueKind == JsonValueKind.String).Select(item => item.GetString())),
        JsonValueKind.Undefined or JsonValueKind.Null => "", _ => value.GetRawText()
    };

    private void RenderFields()
    {
        fields.Children.Clear();
        malformed.Clear();
        foreach (var group in schema.GroupBy(f => f.Group))
        {
            fields.Children.Add(ShellStyle.Heading(group.Key));
            foreach (var f in group)
            {
                var value = draft.Value(f.Path);
                UIElement control;
                if (f.Sensitive || !f.Editable || !CanEdit)
                    control = Text($"{f.Label}: {(f.Sensitive ? value.ValueKind == JsonValueKind.True ? "Configured" : "Not configured" : Display(value))}");
                else if (f.Type == "bool")
                {
                    var toggle = new ToggleSwitch { Header = f.Label, IsOn = value.ValueKind == JsonValueKind.True };
                    toggle.Toggled += (_, _) => Set(JsonSerializer.SerializeToElement(toggle.IsOn));
                    control = toggle;
                }
                else if (f.Type == "enum")
                {
                    var picker = new ComboBox { Header = f.Label, ItemsSource = f.Choices, SelectedItem = Display(value) };
                    picker.SelectionChanged += (_, _) => { if (picker.SelectedItem is string s) Set(JsonSerializer.SerializeToElement(s)); };
                    control = picker;
                }
                else if (f.Type is "string" or "integer" or "number" or "stringList")
                {
                    var box = new TextBox { Header = f.Label, Text = Display(value), AcceptsReturn = f.Type == "stringList" };
                    box.TextChanged += (_, _) =>
                    {
                        JsonElement? parsed = f.Type switch
                        {
                            "string" => JsonSerializer.SerializeToElement(box.Text),
                            "stringList" => JsonSerializer.SerializeToElement(box.Text.Split('\n', StringSplitOptions.RemoveEmptyEntries)),
                            "integer" when long.TryParse(box.Text, CultureInfo.InvariantCulture, out var i) => JsonSerializer.SerializeToElement(i),
                            "number" when decimal.TryParse(box.Text, NumberStyles.Float, CultureInfo.InvariantCulture, out var n) => JsonSerializer.SerializeToElement(n),
                            _ => null
                        };
                        if (parsed is { } v) Set(v); else { malformed.Add(f.Path); Buttons(); }
                    };
                    control = box;
                }
                else control = Text($"{f.Label}: Unsupported field type");
                fields.Children.Add(control);
                if (!f.Sensitive && pending is { } row && DesktopPendingEdits.Assignments(row).TryGetValue(f.Path, out var assignment))
                {
                    fields.Children.Add(Text($"Pending {f.Label}: {Display(assignment)}"));
                    if (row.State != "submitting") fields.Children.Add(Button($"Discard Pending {f.Label}", () => Run(async () => {
                        await PendingEditsView.Revise(owner!, row, DesktopPendingEdits.Assignments(row).Keys.Where(path => path != f.Path).ToHashSet());
                        await LoadAsync();
                    })));
                }
                if (f.Nullable && f.Editable && !f.Sensitive && CanEdit)
                    fields.Children.Add(Button($"Unset {f.Label}", () => { Set(JsonSerializer.SerializeToElement<object?>(null)); RenderFields(); }));
                void Set(JsonElement next) { malformed.Remove(f.Path); draft.Set(f.Path, next); Buttons(); }
            }
        }
        merge.Children.Clear();
        choices.Clear();
        if (draft.Stale)
        {
            merge.Children.Add(Text("Settings changed on the daemon. Review before saving again."));
            if (draft.Fresh is not null)
            {
                foreach (var path in draft.Overlap())
                {
                    var picker = new ComboBox { Header = schema.First(f => f.Path == path).Label, PlaceholderText = "Choose…" };
                    picker.Items.Add("Keep current: " + Display(draft.Fresh.Values.GetValueOrDefault(path)));
                    picker.Items.Add("Use draft: " + Display(draft.Changes[path]));
                    picker.SelectionChanged += (_, _) => { if (picker.SelectedIndex >= 0) choices[path] = picker.SelectedIndex == 1; Buttons(); };
                    merge.Children.Add(picker);
                }
                merge.Children.Add(Button("Review and rebase draft", () => { draft.Review(choices); RenderFields(); }));
            }
        }
        Buttons();
    }

    private void Buttons()
    {
        var stale = owner != null && owner.ConfigRevision != revision;
        foreach (var control in fields.Children.OfType<Control>()) control.IsEnabled = !busy && !draft.Stale && !stale;
        if (merge.Children.LastOrDefault() is Button review)
            review.IsEnabled = !busy && !stale && draft.Overlap().All(choices.ContainsKey);
        save.IsEnabled = !busy && !stale && !draft.Stale && draft.Changes.Count != 0 && malformed.Count == 0;
        restart.Visibility = owner?.ConfigRestartPending == true ? Visibility.Visible : Visibility.Collapsed;
        restart.IsEnabled = !busy && Allows(SettingsOperation.Restart);
        foreach (var control in secrets.Children.OfType<Control>()) control.IsEnabled = !busy;
    }

    private void Accept(JsonElement reply)
    {
        if (!reply.GetProperty("ok").GetBoolean()) throw new GatewayException("protocol");
        owner!.ConfigRestartPending |= reply.GetProperty("restart_pending").GetBoolean();
    }
    private async Task SaveAsync()
    {
        if (draft.Base is not { } basis || draft.Stale || revision != owner!.ConfigRevision || malformed.Count != 0) return;
        if (owner.Storage is { Enabled: true } storage)
        {
            var device = storage.PendingDevice ?? throw new GatewayException("closed");
            await storage.UsePendingEditsAsync(device, edits => edits.Save(DesktopPendingEdits.Target.Config,
                JsonSerializer.SerializeToElement(basis.Hash), JsonSerializer.SerializeToElement(basis.Values),
                JsonSerializer.SerializeToElement(draft.Changes), PendingEditsView.Now, cachedSchema));
            draft.Changes.Clear();
            owner.PendingEditsChanged();
            await LoadAsync();
            ShellStyle.Show(status, "Settings saved for review. Nothing was submitted.", InfoBarSeverity.Success);
            return;
        }
        try
        {
            Accept(await Call(SettingsOperation.Patch, new { baseHash = basis.Hash, restart = "defer",
                changes = draft.Changes.Select(pair => new { path = pair.Key, value = pair.Value }).ToArray() }));
        }
        catch (GatewayException error)
        {
            draft.Stale = true;
            RenderFields();
            await LoadAsync();
            ShellStyle.Show(status, SettingsContract.ConfigConflict(error) ? "Settings changed on the daemon. Review the draft." : "Save not confirmed. " + ErrorText(error, connection?.PairedDeviceId), InfoBarSeverity.Warning);
            return;
        }
        draft.Changes.Clear();
        await LoadAsync();
        ShellStyle.Show(status, "Settings saved.", InfoBarSeverity.Success);
    }

    private async Task LoadSecretsAsync()
    {
        var reply = await Call(SettingsOperation.List);
        stored.Clear();
        otherNames.Clear();
        foreach (var row in reply.GetProperty("entries").EnumerateArray())
        {
            var key = row.GetProperty("name").GetString()!;
            if (row.GetProperty("kind").GetString() == "secret")
                stored[key] = row.TryGetProperty("allowedHosts", out var hosts) && hosts.ValueKind == JsonValueKind.Array
                    ? hosts.EnumerateArray().Select(host => host.GetString()).OfType<string>().ToArray() : [];
            else otherNames.Add(key);
        }
        credentialsLoaded = true;
        secrets.Children.Clear();
        var picker = new ComboBox { Header = "Stored credential", ItemsSource = stored.Keys.Order().ToArray(), PlaceholderText = "Select…" };
        picker.SelectionChanged += (_, _) => { if (picker.SelectedItem is string selected) name.Text = selected; };
        foreach (var item in new UIElement[] { picker, name, password }) secrets.Children.Add(item);
        secrets.Children.Add(Button("Set or replace credential", () => Run(async () =>
        {
            var selected = name.Text.Trim();
            if (!credentialsLoaded || otherNames.Contains(selected) || selected.Length == 0 || password.Password.Length == 0)
            { ShellStyle.Show(status, "Enter a new credential name or select an existing credential.", InfoBarSeverity.Warning); return; }
            var value = password.Password; password.Password = "";
            await Call(SettingsOperation.Set, new { name = selected, kind = "secret", value, allowedHosts = stored.GetValueOrDefault(selected) ?? [] });
            await LoadSecretsAsync();
            ShellStyle.Show(status, "Stored. Associate with the provider separately if needed.", InfoBarSeverity.Success);
        })));
        secrets.Children.Add(Button("Clear credential…", () => Run(async () =>
        {
            var selected = name.Text;
            if (!credentialsLoaded || !stored.ContainsKey(selected) || !await Confirm("Clear stored credential?", "Any provider using this name may stop working.", "Clear")) return;
            await Call(SettingsOperation.Clear, new { name = selected });
            await LoadSecretsAsync();
            ShellStyle.Show(status, "Credential cleared.", InfoBarSeverity.Success);
        })));
        if (schema.Any(f => f.Path == "providers.openai.api_key" && f.Sensitive))
            secrets.Children.Add(Button("Associate with OpenAI", () => Run(async () =>
            {
                if (draft.Base is not { } basis || draft.Stale || draft.Changes.Count > 0 || revision != owner!.ConfigRevision || !credentialsLoaded || !stored.ContainsKey(name.Text))
                { ShellStyle.Show(status, "Select a stored credential and save or review the current draft first.", InfoBarSeverity.Warning); return; }
                try { Accept(await Call(SettingsOperation.Associate, new { baseHash = basis.Hash, kind = "provider", target = "openai", secretName = name.Text, restart = "defer" })); }
                catch (GatewayException error)
                {
                    await LoadAsync();
                    ShellStyle.Show(status, "Association not confirmed. The stored credential can be cleared separately. " + ErrorText(error, connection?.PairedDeviceId), InfoBarSeverity.Error);
                    return;
                }
                await LoadAsync();
                ShellStyle.Show(status, "Credential associated.", InfoBarSeverity.Success);
            })));
    }

    private async Task<bool> Confirm(string title, string description, string action)
    {
        if (!Current || panel.XamlRoot is null) return false;
        dialog = new ContentDialog { XamlRoot = panel.XamlRoot, Title = title, Content = Text(description),
            PrimaryButtonText = action, CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close };
        try { return await dialog.ShowAsync() == ContentDialogResult.Primary && Current; }
        finally { dialog = null; }
    }
    private async Task RestartAsync()
    {
        var scheduled = await owner!.RestartAsync(connection!, (runs, sessions) => Confirm("Restart daemon?",
            $"In-flight runs: {runs}. Active sessions: {sessions}. The outbox is paused.", "Restart"), lifetime.Token);
        if (Current) ShellStyle.Show(status, scheduled ? "Restart requested." : "");
    }
    public void Dispose()
    {
        disposed = true;
        dialog?.Hide();
        signer.Dispose();
        password.Password = "";
        lifetime.Cancel();
        lifetime.Dispose();
    }
}
