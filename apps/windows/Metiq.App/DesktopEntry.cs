using System.Runtime.InteropServices;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Microsoft.UI.Xaml.Automation;
using Microsoft.Windows.AppLifecycle;
using Metiq.App.Gateway;
using Windows.ApplicationModel.Activation;
using Windows.System;
using AppInstance = Microsoft.Windows.AppLifecycle.AppInstance;

namespace Metiq.App;

public partial class DesktopApp
{
    private AppInstance? activationOwner;

    private static string? ProtocolInput(AppActivationArguments activation) =>
        activation.Kind == ExtendedActivationKind.Protocol
            ? (activation.Data as IProtocolActivatedEventArgs)?.Uri.OriginalString ?? ""
            : null;

    private void Redirected(object? sender, AppActivationArguments activation)
    {
        if (ProtocolInput(activation) is { } raw) queue.TryEnqueue(() => OpenLink(raw));
    }

    private void OpenLink(string raw, Shell? shell = null)
    {
        if (quitting || !DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_deep_links)) return;
        shell ??= NewShell(null);
        var link = DesktopLink.Parse(raw);
        var profile = link is null ? null : Profiles.All.FirstOrDefault(p => Guid.TryParse(p.Id, out var id) && id == link.Profile);
        shell.OpenLink(link, profile);
    }

    private void GlobalQuickEntry()
    {
        if (!quitting && statusShell is { } shell)
            _ = shell.QuickEntry();
    }

    internal Func<Task>? ActiveTalkToggle { get; set; }

    private void GlobalTalkToggle()
    {
        if (!quitting && ActiveTalkToggle is { } toggle) _ = toggle();
    }

    internal string GlobalTalkStatus => integration?.TalkStatus ?? TalkHotkey.Off;
    internal int GlobalTalkDigit => ReadDigit("talk-ptt");
    internal string SetGlobalTalkDigit(int digit)
    {
        if (digit is < 0 or > 9) return TalkHotkey.Off;
        File.WriteAllText(Path.Combine(root, "talk-ptt"), digit.ToString(System.Globalization.CultureInfo.InvariantCulture));
        return integration?.ConfigureTalkHotkey(digit) ?? TalkHotkey.Unavailable;
    }

    internal string GlobalHotkeyStatus => integration?.HotkeyStatus ?? QuickEntryHotkey.Off;

    internal int GlobalDigit => ReadDigit("quick-entry");
    private int ReadDigit(string file)
    {
        try
        {
            using var stream = File.OpenRead(Path.Combine(root, file));
            int digit = stream.ReadByte();
            return stream.ReadByte() < 0 && digit is >= '1' and <= '9' ? digit - '0' : 0;
        }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException) { return 0; }
    }

    internal string SetGlobalDigit(int digit)
    {
        if (digit is < 0 or > 9) return QuickEntryHotkey.Off;
        File.WriteAllText(Path.Combine(root, "quick-entry"), digit.ToString(System.Globalization.CultureInfo.InvariantCulture));
        return integration?.ConfigureHotkey(digit) ?? QuickEntryHotkey.Unavailable;
    }

    [DllImport("kernel32")]
    private static extern int GetCurrentPackageFullName(ref uint length, nint name);

    private static void RegisterUnpackagedProtocol()
    {
        uint length = 0;
        const int noPackage = 15700;
        if (GetCurrentPackageFullName(ref length, 0) != noPackage) return;
        try { ActivationRegistrationManager.RegisterForProtocolActivation("metiq", "", "Metiq", ""); }
        catch (Exception error) when (error is COMException or UnauthorizedAccessException or InvalidOperationException)
        {
            // Protocol registration is optional for unpackaged development builds.
        }
    }
}

internal sealed partial class Shell
{
    private ContentDialog? entryDialog;
    private (DesktopLink Link, NativeProfile Profile, DaemonContext Context)? pendingLink;

    private void InstallEntryCommands(CommandBar toolbar)
    {
        if (DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_quick_entry))
        {
            Add("Quick Entry…", VirtualKey.J, VirtualKeyModifiers.Control | VirtualKeyModifiers.Shift, QuickEntry);
            Add("Global Quick Entry Shortcut…", null, VirtualKeyModifiers.None, HotkeySettings);
            Add("Global Talk Toggle…", null, VirtualKeyModifiers.None, TalkHotkeySettings);
        }
        if (DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_command_palette))
            Add("Command Palette…", VirtualKey.K, VirtualKeyModifiers.Control, ShowPalette);

        void Add(string label, VirtualKey? key, VirtualKeyModifiers modifiers, Func<Task> invoke)
        {
            var button = new AppBarButton { Label = label };
            button.Click += async (_, _) => await invoke();
            toolbar.SecondaryCommands.Add(button);
            if (key is not { } value) return;
            var accelerator = new KeyboardAccelerator { Key = value, Modifiers = modifiers };
            accelerator.Invoked += async (_, e) => { e.Handled = true; await invoke(); };
            navigation.KeyboardAccelerators.Add(accelerator);
        }
    }

    private async Task ShowEntryDialog(ContentDialog dialog)
    {
        if (entryDialog is not null || pairDialog is not null || outboxDialog is not null || stopping) return;
        entryDialog = dialog;
        try { await dialog.ShowAsync(); }
        catch (COMException) { presentationError = "Another dialog is already open."; Render(); }
        finally { entryDialog = null; }
    }

    private async Task HotkeySettings()
    {
        var field = new ComboBox { Header = "Global Shortcut",
            ItemsSource = new[] { "Off" }.Concat(Enumerable.Range(1, 9).Select(i => $"Ctrl+Alt+Shift+{i}")).ToArray(),
            SelectedIndex = app.GlobalDigit };
        var message = new TextBlock { Text = app.GlobalHotkeyStatus, TextWrapping = TextWrapping.Wrap };
        field.SelectionChanged += (_, _) =>
        {
            try { message.Text = app.SetGlobalDigit(field.SelectedIndex); }
            catch (Exception e) when (e is IOException or UnauthorizedAccessException)
            { message.Text = "Could not save the setting. Use Quick Entry from the menu or Ctrl+Shift+J."; }
        };
        await ShowEntryDialog(new ContentDialog { Title = "Quick Entry Shortcut", XamlRoot = navigation.XamlRoot,
            Content = new StackPanel { Spacing = 8, Children = { field, message } }, CloseButtonText = "Close" });
    }

    private async Task TalkHotkeySettings()
    {
        var field = new ComboBox { Header = "Global Talk Toggle",
            ItemsSource = new[] { "Off" }.Concat(Enumerable.Range(1, 9).Select(i => $"Ctrl+Alt+{i}")).ToArray(),
            SelectedIndex = app.GlobalTalkDigit };
        var message = new TextBlock { Text = app.GlobalTalkStatus, TextWrapping = TextWrapping.Wrap };
        field.SelectionChanged += (_, _) =>
        {
            try { message.Text = app.SetGlobalTalkDigit(field.SelectedIndex); }
            catch (Exception e) when (e is IOException or UnauthorizedAccessException)
            { message.Text = "Could not save the Talk toggle. Hold F8 in Talk instead."; }
        };
        await ShowEntryDialog(new ContentDialog { Title = "Talk Shortcut", XamlRoot = navigation.XamlRoot,
            Content = new StackPanel { Spacing = 8, Children = { field, message } }, CloseButtonText = "Close" });
    }

    internal async Task QuickEntry()
    {
        if (entryDialog is not null || stopping) return;
        Restore();
        if (Context is not { Connection: { } connection } context ||
            Tenancy.Availability(connection, Tenancy.Agents, "agents.list") != ManagementAvailability.Available)
        {
            presentationError = "Connect to a daemon with agent access to open Quick Entry.";
            Render();
            return;
        }
        var generation = context.Generation;
        var agents = new ComboBox { Header = "Agent", PlaceholderText = "Choose an Agent" };
        var draft = new TextBox { Header = "Unsent Draft", AcceptsReturn = true, TextWrapping = TextWrapping.Wrap,
            MinHeight = 120, IsEnabled = false };
        var message = new TextBlock { Text = "Loading agents…", TextWrapping = TextWrapping.Wrap };
        agents.SelectionChanged += (_, _) =>
        {
            draft.Text = "";
            draft.IsEnabled = agents.SelectedItem is string && Context == context &&
                context.Generation == generation && context.Status == "ready";
        };
        var dialog = new ContentDialog { Title = "Quick Entry", XamlRoot = navigation.XamlRoot, CloseButtonText = "Close",
            Content = new StackPanel { Spacing = 8, Children = { new TextBlock { Text = $"Daemon: {context.Profile.Id}" },
                agents, draft, message } } };
        dialog.Opened += async (_, _) =>
        {
            try
            {
                var reply = await connection.CallAsync("agents.list", new { }, lifetime.Token);
                if (entryDialog != dialog || Context != context || context.Generation != generation ||
                    context.Status != "ready") return;
                string[] ids = reply.At("agents") is { ValueKind: JsonValueKind.Array } rows
                    ? rows.EnumerateArray().Select(row => row.String("agent_id")).OfType<string>()
                        .Where(id => id.Length > 0).Distinct().ToArray() : [];
                agents.ItemsSource = ids;
                message.Text = ids.Length > 0 ? "Local draft only. Closing this window discards it." : "No agents available.";
                agents.Focus(FocusState.Programmatic);
            }
            catch (Exception e) when (e is GatewayException or OperationCanceledException)
            { message.Text = "Agents are unavailable."; }
        };
        bool openTalk = false;
        if (TalkRelay.Available(connection) && dialog.Content is StackPanel content)
        {
            var talk = new Button { Content = "Talk…" };
            talk.Click += (_, _) => { openTalk = true; dialog.Hide(); };
            content.Children.Add(talk);
        }
        void CheckBinding()
        {
            if (context.Generation != generation || context.Status != "ready") dialog.Hide();
        }
        context.Changed += CheckBinding;
        try { await ShowEntryDialog(dialog); }
        finally { context.Changed -= CheckBinding; }
        if (openTalk && Context == context && context.Generation == generation) await OpenTalk();
    }

    private sealed record PaletteRow(string Label, NativeProfile? Profile, Destination Target);

    private async Task ShowPalette()
    {
        if (entryDialog is not null || stopping) return;
        var rows = WorkspaceState.RouteIds.Select(id => new PaletteRow(id, null, new(Enum.Parse<Route>(id, true)))).ToList();
        foreach (var profile in app.Profiles.All)
        {
            rows.Add(new($"Daemon: {profile.Endpoint}", profile, new(Route.Overview)));
            var context = app.Desktop.Find(profile.Id);
            if (context?.Status != "ready" || !context.EntrySessionReadFinished || context.SessionsSaved ||
                !context.AllowsDesktopRead(DesktopContract.Feature.Feature_sessions) ||
                context.Sessions.At("sessions") is not { ValueKind: JsonValueKind.Array } sessionRows) continue;
            var agents = new HashSet<string>(StringComparer.Ordinal);
            foreach (var row in sessionRows.EnumerateArray())
            {
                if (row.String("key") is not { } key || !DesktopLink.HasSession(context, key)) continue;
                rows.Add(new($"Session: {key}", profile, new(Route.Chat, key)));
                if (row.String("agentId") is { } agent &&
                    context.AllowsDesktopRead(DesktopContract.Feature.Feature_agents_read) && agents.Add(agent))
                    rows.Add(new($"Agent: {agent} — {key}", profile, new(Route.Chat, key)));
            }
        }
        var search = new TextBox { PlaceholderText = "Search daemons, agents, sessions and routes" };
        AutomationProperties.SetName(search, search.PlaceholderText);
        var results = new ListView { MaxHeight = 290, MinHeight = 210, DisplayMemberPath = nameof(PaletteRow.Label),
            IsItemClickEnabled = true, ItemsSource = rows };
        search.TextChanged += (_, _) =>
            results.ItemsSource = rows.Where(row => row.Label.Contains(search.Text, StringComparison.CurrentCultureIgnoreCase)).ToArray();
        var dialog = new ContentDialog { Title = "Command Palette", XamlRoot = navigation.XamlRoot,
            Content = new StackPanel { Spacing = 8, Children = { search, results } }, CloseButtonText = "Cancel" };
        dialog.Opened += (_, _) => search.Focus(FocusState.Programmatic);
        results.ItemClick += (_, e) => { if (e.ClickedItem is PaletteRow row) Navigate(row); };
        results.KeyDown += (_, e) => { if (e.Key == VirtualKey.Enter && results.SelectedItem is PaletteRow row) Navigate(row); };
        search.KeyDown += (_, e) =>
        {
            if (e.Key == VirtualKey.Enter && results.Items.FirstOrDefault() is PaletteRow row) Navigate(row);
        };
        await ShowEntryDialog(dialog);

        void Navigate(PaletteRow row)
        {
            if (row.Profile is { } profile)
            {
                if (row.Target.Resource is { } key && (app.Desktop.Find(profile.Id) is not { } c || !DesktopLink.HasSession(c, key))) return;
                Select(profile, navigationOnly: true);
                if (Context?.Profile.Id != profile.Id) return;
                RefreshPicker(profile.Id);
            }
            presentationError = null;
            Go(row.Target);
            dialog.Hide();
            Render();
        }
    }

    internal void OpenLink(DesktopLink? link, NativeProfile? profile)
    {
        ClearLink();
        if (link is null || profile is null) { LinkUnavailable(); return; }
        try
        {
            _ = profile.GatewayUri();
            var context = app.Desktop.Activate(profile, navigationOnly: true);
            pendingLink = (link, profile, context);
            context.Changed += ResolveLink;
            presentationError = "Waiting for daemon authorization…";
            Restore();
            ResolveLink();
        }
        catch (Exception e) when (e is InvalidDataException or NotSupportedException or InvalidOperationException)
        { LinkUnavailable(); }
    }

    private void ResolveLink()
    {
        if (stopping || pendingLink is not { } request) return;
        var resolution = request.Link.Resolve(request.Context);
        if (resolution == DesktopLink.Resolution.Waiting) return;
        ClearLink();
        if (resolution != DesktopLink.Resolution.Navigate) { LinkUnavailable(); return; }
        Select(request.Profile, navigationOnly: true);
        RefreshPicker(request.Profile.Id);
        Go(request.Link.Target);
        Render();
    }

    private void ClearLink()
    {
        if (pendingLink is { } request) request.Context.Changed -= ResolveLink;
        pendingLink = null;
    }

    private void LinkUnavailable()
    {
        Go(new(Route.Overview));
        presentationError = "Link unavailable.";
        Restore();
    }
}
