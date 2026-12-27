using System.Collections.ObjectModel;
using System.Net.NetworkInformation;
using System.Text.Json;
using Microsoft.UI.Dispatching;
using Metiq.App.Gateway;
using Microsoft.UI.Windowing;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Markup;
using Microsoft.UI.Xaml.Media;

namespace Metiq.App;

public partial class DesktopApp : Application
{
    private readonly List<Shell> windows = [];
    private ProfileStore? profiles;
    private DpapiVault? vault;
    private DesktopRegistry? desktop;
    private DispatcherQueue queue = null!;
    private Mutex? instance;
    private bool quitting;
    private OSIntegration? integration;
    private Shell? statusShell;
    internal bool HasTray => integration?.HasTray == true;
    private string root = null!;
    internal ProfileStore Profiles => profiles!;
    internal Pairing Pairing => new(Profiles, vault!);
    internal DpapiVault OnboardingVault => vault!;
    internal string OnboardingMetadata => root;
    internal DesktopRegistry Desktop => desktop!;
    internal bool WebEngineAvailable { get; private set; }

    public DesktopApp()
    {
        InitializeComponent();
        FocusVisualKind = Microsoft.UI.Xaml.FocusVisualKind.HighVisibility;
    }

    protected override async void OnLaunched(LaunchActivatedEventArgs args)
    {
        queue = DispatcherQueue.GetForCurrentThread();
        SynchronizationContext.SetSynchronizationContext(new DispatcherQueueSynchronizationContext(queue));
#if DEBUG
        if (Environment.GetEnvironmentVariable("METIQ_W83_TRAY_TRACE") is { Length: > 0 } trayTrace)
        {
            TrayEngineCheck.Run(this, queue, trayTrace);
            return;
        }
        if (Environment.GetEnvironmentVariable("METIQ_W96_RESULT") is { Length: > 0 } result &&
            Environment.GetEnvironmentVariable("METIQ_W96_TRACE_ROOT") is { Length: > 0 } traces)
        {
            _ = WebComponentEngineChecks.RunAsync(result, traces);
            return;
        }
#endif
        string? qualificationRoot = null;
#if METIQ_EXPERIMENTAL_RELAY_CHAT
        var configuredRoot = Environment.GetEnvironmentVariable("METIQ_RELAY_CHAT_QUALIFICATION_ROOT");
        if (!string.IsNullOrEmpty(configuredRoot))
        {
            if (!Path.IsPathFullyQualified(configuredRoot)) { Exit(); return; }
            qualificationRoot = Path.GetFullPath(configuredRoot);
        }
#endif
        var instanceKey = "Metiq.Desktop.ProfileWriter";
        if (qualificationRoot is not null)
            instanceKey += "." + Convert.ToHexString(System.Security.Cryptography.SHA256.HashData(System.Text.Encoding.UTF8.GetBytes(qualificationRoot.ToUpperInvariant())));
        var activation = Microsoft.Windows.AppLifecycle.AppInstance.GetCurrent().GetActivatedEventArgs();
        var owner = Microsoft.Windows.AppLifecycle.AppInstance.FindOrRegisterForKey(instanceKey);
        if (!owner.IsCurrent)
        {
            if (activation.Kind == Microsoft.Windows.AppLifecycle.ExtendedActivationKind.Protocol)
                await owner.RedirectActivationToAsync(activation);
            Exit();
            return;
        }
        activationOwner = owner;
        owner.Activated += Redirected;
        var protocolInput = qualificationRoot is null ? ProtocolInput(activation) : null;
        instance = new Mutex(true, @"Local\" + instanceKey, out bool isOwner);
        if (!isOwner) { instance.Dispose(); Exit(); return; }
        try
        {
            root = qualificationRoot ?? Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "Metiq", "Desktop");
            profiles = new ProfileStore(root);
            vault = new DpapiVault(root);
            desktop = new DesktopRegistry(profile => new DaemonContext(profile,
                async (binding, cancel) => await global::Metiq.Gateway.DialAsync(binding, vault, cancel),
                storage: Storage(profile)));
            WebEngineAvailable = WebComponentHost.EngineAvailable;
            NetworkChange.NetworkAddressChanged += NetworkChanged;
            var shell = NewShell(protocolInput is null ? Profiles.Selected : null);
            statusShell = shell;
            if (qualificationRoot is not null)
            {
                // Qualification instances must not register handlers, tray or hotkeys
                // under the normal desktop app identity.
                shell.Restore();
                return;
            }
            InitializeWakeWord();
            integration = new OSIntegration(queue, WinRT.Interop.WindowNative.GetWindowHandle(shell.Window),
                shell.Restore, OpenNotification, TrayMenu, quickEntry: GlobalQuickEntry, talkToggle: GlobalTalkToggle,
                sessionLock: locked => wakeWord?.SetLocked(locked));
            InitializeWakePreference();
            integration.ConfigureHotkey(GlobalDigit);
            integration.ConfigureTalkHotkey(GlobalTalkDigit);
            if (DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_deep_links)) RegisterUnpackagedProtocol();
            UpdateStatus(shell);
            if (protocolInput is not null) OpenLink(protocolInput, shell);
            else if (!args.Arguments.Split(' ', StringSplitOptions.RemoveEmptyEntries).Contains("--background") || !HasTray)
                shell.Restore();
        }
        catch (Exception e) when (e is IOException or InvalidDataException or UnauthorizedAccessException)
        {
            var failure = new Window
            {
                Title = "Metiq",
                Content = new TextBlock { Text = "Desktop state could not be opened. Check its location and permissions.", TextWrapping = TextWrapping.Wrap }
            };
            failure.Activate();
        }
    }

    internal DesktopStorageLifecycle Storage(NativeProfile profile) => new(root, profile, vault!);

    private Shell NewShell(string? selected)
    {
        var shell = new Shell(this, selected);
        windows.Add(shell);
        return shell;
    }

    internal void Open(string? selected)
    {
        if (!quitting) NewShell(selected).Restore();
    }

    internal void UpdateStatus(Shell shell)
    {
        if (statusShell == shell)
        {
            integration?.Observe(shell.Context, shell.Foreground);
            RefreshWakeTarget();
        }
    }

    internal void SessionCompleted(Shell shell, DaemonContext context, string key)
    {
        if (statusShell == shell && !shell.Foreground &&
            context.AllowsDesktopRead(DesktopContract.Feature.Feature_sessions) &&
            DesktopNotificationRoute.Create(context.Profile.Id, key) is { } route) integration?.Notify(route);
    }

    private void OpenNotification(DesktopNotificationRoute route)
    {
        if (quitting || statusShell is not { } primary) return;
        var shell = windows.FirstOrDefault(w => w.Context?.Profile.Id == route.Profile) ?? primary;
        shell.OpenRoute(route);
    }

    private IReadOnlyList<(string Text, Action Action)> TrayMenu()
    {
        if (statusShell is not { } shell) return [];
        List<(string, Action)> items = [("Open Metiq", shell.Restore)];
        if (shell.Context is { } context)
        {
            if (context.AllowsDesktopRead(DesktopContract.Feature.Feature_history))
            {
                if (DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_quick_entry))
                    items.Add(("Quick Entry", () => _ = shell.QuickEntry()));
                var index = 0;
                foreach (var key in context.RecentSessionKeys().Take(5))
                    if (DesktopNotificationRoute.Create(context.Profile.Id, key) is { } route)
                        items.Add(($"Recent Session {++index}", () => OpenNotification(route)));
            }
            if (context.AllowsDesktopRead(DesktopContract.Feature.Feature_approvals_read) &&
                DesktopNotificationRoute.Create(context.Profile.Id) is { } inbox)
                items.Add(("Inbox", () => OpenNotification(inbox)));
        }
        if (DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_daemon_service))
            items.Add(("Local Service Status", () => _ = shell.ShowServiceStatus()));
        items.Add(("Quit Metiq", () => _ = QuitAsync()));
        return items;
    }

    private void NetworkChanged(object? sender, EventArgs args) =>
        queue.TryEnqueue(() => { if (!quitting) Desktop.NetworkChanged(); });

    internal async Task QuitAsync()
    {
        if (quitting) return;
        quitting = true;
        wakeWord?.SetEnabled(false);
        NetworkChange.NetworkAddressChanged -= NetworkChanged;
        foreach (var shell in windows) shell.Stop();
        try
        {
            await Task.WhenAll(windows.Select(shell => shell.DrainPairingAsync()).Append(Desktop.QuitAsync()));
        }
        catch (GatewayException)
        {
            var first = windows.First();
            first.Window.Activate();
            await new ContentDialog
            {
                XamlRoot = ((FrameworkElement)first.Window.Content).XamlRoot,
                Title = "Connection closure unconfirmed",
                CloseButtonText = "Exit"
            }.ShowAsync();
        }
        finally
        {
            if (activationOwner is not null) activationOwner.Activated -= Redirected;
            integration?.Dispose();
            foreach (var shell in windows) shell.Window.Close();
            instance?.ReleaseMutex();
            instance?.Dispose();
            Exit();
        }
    }
}

internal sealed partial class Shell
{
    private readonly DesktopApp app;
    private readonly WorkspaceState workspace = new();
    private readonly CancellationTokenSource lifetime = new();
    private const int MinimumWidth = 440;
    private readonly NavigationView navigation = new() {
        IsSettingsVisible = false, IsBackButtonVisible = NavigationViewBackButtonVisible.Collapsed,
        PaneDisplayMode = NavigationViewPaneDisplayMode.Auto, OpenPaneLength = 184, CompactPaneLength = 48,
        // Skip the minimal mode: keep labeled tooltips available on the compact rail.
        CompactModeThresholdWidth = 1, ExpandedModeThresholdWidth = 680
    };
    private readonly ScrollViewer pageScroll = new();
    private Route? displayedRoute;
    private readonly Grid workspaceBody = new();
    private readonly Expander wakeSection;
    private readonly Expander storageSection;
    private readonly ComboBox picker = new() { Header = "Daemon profile", DisplayMemberPath = nameof(NativeProfile.Endpoint), MaxWidth = 340 };
    private readonly TextBlock status = new() { TextWrapping = TextWrapping.Wrap };
    private readonly InfoBar shellNotice = ShellStyle.Status();
    private readonly PendingEditsView pendingEdits = new();
    private readonly TextBlock heading = ShellStyle.Heading("", page: true);
    private readonly ContentControl management = new() { HorizontalContentAlignment = HorizontalAlignment.Stretch };
    private readonly ContentControl libraryManagement = new()
        { HorizontalContentAlignment = HorizontalAlignment.Stretch, VerticalContentAlignment = VerticalAlignment.Stretch, Visibility = Visibility.Collapsed };
    private readonly RowDefinition workspaceHeader = new() { Height = new GridLength(1, GridUnitType.Star) };
    private ManagementPage? managementPage;
    private TasksPage? tasksPage;
    private readonly System.Runtime.CompilerServices.ConditionalWeakTable<DaemonContext, TaskVisualOrder> taskOrders = new();
    private InboxPage? inbox;
    private readonly ContentControl inboxHost = new() { HorizontalContentAlignment = HorizontalAlignment.Stretch };
    private CapabilitiesPage? capabilitiesPage;
    private SettingsPage? settingsPage;
    private TenancyPage? tenancyPage;
    private readonly ContentControl tenancyHost = new() { HorizontalContentAlignment = HorizontalAlignment.Stretch };
    private readonly TextBlock detail = new() { TextWrapping = TextWrapping.Wrap };
    private readonly ComboBox sessions = new() { Header = "Session", Visibility = Visibility.Collapsed, MaxWidth = 340 };
    private readonly Button older = new() { Content = "Load older messages", Visibility = Visibility.Collapsed };
    private readonly ListView transcript = new() { IsItemClickEnabled = false, SelectionMode = ListViewSelectionMode.Single, Visibility = Visibility.Collapsed, MaxHeight = 420 };
    private readonly ObservableCollection<TimelineRow> timelineRows = [];
    private readonly StackPanel toolCards = new() { Spacing = 4 };
    private readonly Expander reasoningCard = new() { Header = "Model reasoning", Visibility = Visibility.Collapsed,
        Content = new TextBlock { TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true } };
    private string? reasoningRun;
    private readonly Dictionary<(string Turn, string Call), Expander> visibleTools = [];
    private long? toolPresentation;
    private readonly Button latest = new() { Content = "Jump to latest", Visibility = Visibility.Collapsed };
    private ScrollViewer? transcriptScroll;
    private long? timelinePresentation;
    private bool followLatest = true;

    private sealed record TimelineRow(string? EntryID, string Text);
    private readonly ConnectionsSurface connections;
    private readonly StackPanel outbox = new() { Spacing = 8 };
    private ContentDialog? outboxDialog;
    private readonly TextBox draft = new() { Header = "Message", AcceptsReturn = true };
    private readonly Button send = new() { Content = "Send" };
    private readonly Pivot chatTabs = new() { Visibility = Visibility.Collapsed };
    private readonly PivotItem conversationTab = new() { Header = "Conversation" };
    private readonly PivotItem changesTab = new() { Header = "Changes" };
    private readonly StackPanel changesPanel = new() { Spacing = 8 };
    private (IOperatorConnection Owner, string Session, long Presentation)? changesBinding;
    private bool changesLoaded;
    private readonly Button chatControls = new() { Content = "Model and thinking…", Visibility = Visibility.Collapsed };
    private readonly Button attach = new() { Content = "Attach and send…", Visibility = Visibility.Collapsed };
    private readonly Button steer = new() { Content = "Steer run", Visibility = Visibility.Collapsed };
    private readonly StackPanel composer = new() { Spacing = 8, Visibility = Visibility.Collapsed };
    private readonly ToggleSwitch offline = new() { Header = "Allow Offline Storage" };
    private readonly StackPanel storageSettings = new() { Spacing = ShellStyle.SectionSpacing };
    private bool sending;

    private bool stopping, updating;
    private Task? pairing;
    private ContentDialog? pairDialog;
    private string? presentationError;
    private DesktopNotificationRoute? pendingRoute;
    internal DaemonContext? Context => workspace.Context;
    internal bool Foreground { get; private set; }
    public Window Window { get; } = new() { Title = HelperTrust.WindowTitle };

    public Shell(DesktopApp app, string? selected)
    {
        this.app = app;
        connections = new ConnectionsSurface(lifetime.Token);
        var toolbar = new CommandBar { DefaultLabelPosition = CommandBarDefaultLabelPosition.Right };
        Command("Add Daemon…", () => pairing is { IsCompleted: false } ? pairing : pairing = OnboardAsync(), primary: true);
        Command("New window", () => { app.Open((picker.SelectedItem as NativeProfile)?.Id); return Task.CompletedTask; });
        Command("Disconnect", DisconnectAsync);
        Command("Refresh outbox", () => workspace.Context?.RefreshOutboxAsync() ?? Task.CompletedTask);
        Command("Quit", app.QuitAsync);
        InstallEntryCommands(toolbar);
        if (DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_app_autostart))
        {
            var login = new AppBarToggleButton { Label = "Open Metiq at Login", IsChecked = OSIntegration.LoginEnabled() };
            AutomationProperties.SetHelpText(login, "Opens the desktop app only. Does not change the local daemon service.");
            login.Click += (_, _) =>
            {
                try { OSIntegration.SetLogin(login.IsChecked == true); }
                catch (Exception e) when (e is IOException or UnauthorizedAccessException or System.Security.SecurityException or InvalidOperationException)
                {
                    presentationError = "The app login setting could not be changed.";
                    Render();
                }
                login.IsChecked = OSIntegration.LoginEnabled();
            };
            toolbar.SecondaryCommands.Add(login);
        }
        void Command(string label, Func<Task> execute, bool primary = false)
        {
            var button = new AppBarButton { Label = label };
            if (primary) button.Icon = new SymbolIcon(Symbol.Add);
            button.Click += async (_, _) =>
            {
                if (stopping) return;
                try { await execute(); }
                catch (Exception e) when (e is IOException or InvalidDataException or UnauthorizedAccessException or GatewayException or System.Security.Cryptography.CryptographicException)
                {
                    presentationError = "Operation not confirmed. Check connection or local state before trying again.";
                    Render();
                }
            };
            (primary ? toolbar.PrimaryCommands : toolbar.SecondaryCommands).Add(button);
        }

        AutomationProperties.SetName(picker, "Daemon profile");
        AutomationProperties.SetName(sessions, "Session");
        AutomationProperties.SetName(transcript, "Session history");
        transcript.ItemsPanel = (ItemsPanelTemplate)XamlReader.Load("""
            <ItemsPanelTemplate xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation">
                <ItemsStackPanel ItemsUpdatingScrollMode="KeepItemsInView"/>
            </ItemsPanelTemplate>
            """);
        transcript.ItemTemplate = (DataTemplate)XamlReader.Load("""
            <DataTemplate xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation">
                <TextBlock Text="{Binding Text}" TextWrapping="Wrap" IsTextSelectionEnabled="True"/>
            </DataTemplate>
            """);
        transcript.ItemsSource = timelineRows;
        WireVoice();
        transcript.Loaded += (_, _) =>
        {
            transcriptScroll = FindScrollViewer(transcript);
            if (transcriptScroll is not null) transcriptScroll.ViewChanged += TimelineScrolled;
        };
        transcript.Unloaded += (_, _) =>
        {
            if (transcriptScroll is not null) transcriptScroll.ViewChanged -= TimelineScrolled;
            transcriptScroll = null;
        };
        latest.Click += (_, _) => { followLatest = true; JumpToLatest(); };
        AutomationProperties.SetLiveSetting(status, AutomationLiveSetting.Polite);
        composer.Children.Add(draft);
        ShellStyle.Primary(send);
        composer.Children.Add(send);
        composer.Children.Add(steer);
        composer.Children.Add(attach);
        composer.Children.Add(chatControls);
        chatControls.Click += async (_, _) =>
        {
            if (sending || stopping || !workspace.CanEditChatControls) return;
            var revision = workspace.PresentationRevision;
            sending = true;
            Render();
            try
            {
                if (await workspace.EditChatControlsAsync(async (session, models) =>
                {
                    string[] levels = ["Keep current setting", "inherit", "off", "minimal", "low", "medium", "high", "xhigh", "max", "adaptive"];
                    var model = new ComboBox { Header = "Model", ItemsSource = new[] { "Keep current setting", "Use agent default" }.Concat(models).ToArray(), SelectedIndex = 0 };
                    var thinking = new ComboBox { Header = "Thinking level", ItemsSource = levels, SelectedIndex = 0 };
                    var box = new StackPanel { Spacing = 8 };
                    box.Children.Add(new TextBlock { Text = $"Changes apply to future turns in {session}.", TextWrapping = TextWrapping.Wrap });
                    box.Children.Add(model);
                    box.Children.Add(thinking);
                    var dialog = new ContentDialog { XamlRoot = navigation.XamlRoot, Title = "Model and thinking", Content = box,
                        PrimaryButtonText = "Apply to session", CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close };
                    if (await dialog.ShowAsync() != ContentDialogResult.Primary) return null;
                    return (model.SelectedIndex == 1 ? "" : model.SelectedIndex > 1 ? models[model.SelectedIndex - 2] : null,
                        thinking.SelectedIndex > 0 ? levels[thinking.SelectedIndex] : null);
                }, lifetime.Token) && revision == workspace.PresentationRevision) presentationError = "Session settings saved";
            }
            catch (Exception e) when (e is GatewayException or OperationCanceledException or System.Runtime.InteropServices.COMException)
            { if (revision == workspace.PresentationRevision) presentationError = "Session settings were not confirmed."; }
            finally { sending = false; Render(); }
        };
        attach.Click += async (_, _) =>
        {
            if (sending || stopping || !workspace.CanAttach || string.IsNullOrWhiteSpace(draft.Text)) return;
            var revision = workspace.PresentationRevision;
            var submitted = draft.Text;
            sending = true;
            Render();
            try
            {
                var accepted = await workspace.SendAttachmentAsync(submitted, async extensions =>
                {
                    var picker = new Windows.Storage.Pickers.FileOpenPicker { CommitButtonText = "Attach and send" };
                    WinRT.Interop.InitializeWithWindow.Initialize(picker, WinRT.Interop.WindowNative.GetWindowHandle(Window));
                    foreach (var extension in extensions) picker.FileTypeFilter.Add(extension);
                    return (await picker.PickSingleFileAsync())?.Path;
                }, lifetime.Token);
                if (accepted && revision == workspace.PresentationRevision && submitted == workspace.Draft) workspace.Draft = "";
            }
            catch (Exception e) when (e is GatewayException or IOException or UnauthorizedAccessException or
                OperationCanceledException or System.Runtime.InteropServices.COMException)
            {
                if (revision == workspace.PresentationRevision)
                    presentationError = "Attachment not confirmed. Use a PNG or JPEG within the daemon’s limits. The draft was kept.";
            }
            finally { sending = false; Render(); }
        };
        steer.Click += async (_, _) =>
        {
            if (sending || stopping || workspace.SteeringRun is not { } run || string.IsNullOrWhiteSpace(draft.Text)) return;
            var revision = workspace.PresentationRevision;
            var text = draft.Text;
            sending = true;
            Render();
            try
            {
                var accepted = await workspace.SteerAsync(text, run, lifetime.Token);
                if (accepted is not null && revision == workspace.PresentationRevision)
                {
                    presentationError = accepted.Value ? "Steering queued for this run" : "Run already finished";
                    if (accepted.Value && text == workspace.Draft) workspace.Draft = "";
                }
            }
            catch (Exception e) when (e is GatewayException or OperationCanceledException)
            {
                if (revision == workspace.PresentationRevision) presentationError = e is GatewayException rejection
                    ? Management.ErrorText(rejection) : "Steering could not be confirmed. The draft was kept.";
            }
            finally { sending = false; Render(); }
        };
        WireWakePreference();
        storageSettings.Children.Add(offline);
        storageSettings.Children.Add(new TextBlock { Text = DesktopStorageLifecycle.Notice, TextWrapping = TextWrapping.Wrap });
        offline.Toggled += async (_, _) =>
        {
            if (updating || stopping || workspace.Context is not { Storage: { } cache } context) return;
            try { await cache.SetEnabledAsync(offline.IsOn); }
            catch (Exception e) when (e is IOException or UnauthorizedAccessException or InvalidOperationException or System.Security.Cryptography.CryptographicException)
            {
                if (workspace.Context == context) presentationError = "Could not update offline storage.";
            }
            Render();
        };
        draft.TextChanged += (_, _) =>
        {
            if (!updating) workspace.Draft = draft.Text;
            attach.IsEnabled = steer.IsEnabled = !sending && !string.IsNullOrWhiteSpace(draft.Text);
            send.IsEnabled = !sending && workspace.CanSend && !string.IsNullOrWhiteSpace(draft.Text);
        };
        send.Click += async (_, _) =>
        {
            if (sending || stopping || !workspace.CanSend) return;
            sending = true;
            Render();
            var value = draft.Text;
            var owner = workspace.Context;
            var destination = workspace.Destination;
            try
            {
                if (await workspace.SendAsync(value, lifetime.Token) && value == workspace.Draft) workspace.Draft = "";
            }
            catch (Exception e) when (e is GatewayException or IOException or UnauthorizedAccessException or
                InvalidOperationException or OperationCanceledException or Microsoft.Data.Sqlite.SqliteException or System.Security.Cryptography.CryptographicException)
            {
                if (workspace.Context == owner && workspace.Destination == destination) presentationError = "Send could not be confirmed. The draft was kept.";
            }
            finally { sending = false; Render(); }
        };
        var panel = new StackPanel { Padding = new Thickness(ShellStyle.PagePadding), Spacing = ShellStyle.SectionSpacing };
        wakeSection = ShellStyle.Section("Wake word", wakePreferences, "Microphone and listening preferences");
        storageSection = ShellStyle.Section("Offline storage", storageSettings, "Encrypted snapshots and pending edits");
        older.Click += async (_, _) =>
        {
            followLatest = false;
            latest.Visibility = Visibility.Visible;
            await workspace.LoadOlderAsync();
        };
        var conversation = new StackPanel { Spacing = 12 };
        foreach (var control in new UIElement[] { older, transcript, latest, reasoningCard, toolCards, outbox, chatTalk, composer })
            conversation.Children.Add(control);
        conversationTab.Content = conversation;
        changesTab.Content = changesPanel;
        chatTabs.Items.Add(conversationTab);
        chatTabs.SelectionChanged += (_, _) => LoadSessionChanges();
        foreach (var control in new UIElement[] { heading, picker, status, shellNotice, wakeIndicator, pendingEdits.Content, detail,
                     management, tenancyHost, inboxHost, sessions, chatTabs, connections.View, wakeSection, storageSection })
            panel.Children.Add(control);
        workspaceBody.RowDefinitions.Add(workspaceHeader);
        workspaceBody.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        pageScroll.Content = panel;
        workspaceBody.Children.Add(pageScroll);
        Grid.SetRow(libraryManagement, 1);
        libraryManagement.Margin = new Thickness(ShellStyle.PagePadding, 0, ShellStyle.PagePadding, ShellStyle.SectionSpacing);
        workspaceBody.Children.Add(libraryManagement);
        var body = new Grid();
        body.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        body.RowDefinitions.Add(new RowDefinition { Height = new GridLength(1, GridUnitType.Star) });
        body.Children.Add(toolbar);
        Grid.SetRow(workspaceBody, 1);
        body.Children.Add(workspaceBody);
        navigation.Content = body;
        foreach (var id in WorkspaceState.RouteIds)
        {
            var route = Enum.Parse<Route>(id, ignoreCase: true);
            var label = route.ToString();
            var item = new NavigationViewItem { Content = label, Tag = route, Icon = new SymbolIcon(route switch {
                Route.Overview => Symbol.Home, Route.Chat => Symbol.Message, Route.Tasks => Symbol.List,
                Route.Routines => Symbol.Clock, Route.Library => Symbol.Folder, Route.Capabilities => Symbol.AllApps,
                Route.Connections => Symbol.Link, Route.Settings => Symbol.Setting, Route.Diagnostics => Symbol.Repair,
                Route.Workspace => Symbol.OpenFile, _ => Symbol.Page
            }) };
            AutomationProperties.SetName(item, label);
            ToolTipService.SetToolTip(item, label);
            navigation.MenuItems.Add(item);
        }
        navigation.SelectionChanged += (_, e) =>
        {
            if (!updating && e.SelectedItem is NavigationViewItem { Tag: Route route })
            {
                ClearLink();
                workspace.Navigate(workspace.Context, new(route));
                presentationError = null;
                Render();
            }
        };
        sessions.SelectionChanged += async (_, _) =>
        {
            if (updating || sessions.SelectedItem is not string session) return;
            workspace.Navigate(workspace.Context, new(Route.Chat, session));
            presentationError = null;
            try { await workspace.LoadHistoryAsync(lifetime.Token); }
            catch (GatewayException) { }
            catch (OperationCanceledException) when (stopping) { }
            Render();
        };
        picker.SelectionChanged += (_, _) =>
        {
            if (!updating && picker.SelectedItem is NativeProfile profile) Select(profile);
        };
        void UpdateMinimumWidth(XamlRoot root)
        {
            var minimum = (int)Math.Ceiling(MinimumWidth * root.RasterizationScale);
            if (Window.AppWindow.Presenter is OverlappedPresenter presenter && presenter.PreferredMinimumWidth != minimum)
                presenter.PreferredMinimumWidth = minimum;
        }
        navigation.Loaded += (_, _) =>
        {
            var root = navigation.XamlRoot;
            UpdateMinimumWidth(root);
            root.Changed += (sender, _) => UpdateMinimumWidth(sender);
        };
        Window.Content = navigation;
        Window.AppWindow.Closing += (_, args) =>
        {
            if (stopping) return;
            args.Cancel = true;
            workspace.Hide();
            ClearTenancy();
            ClearManagement();
            if (app.HasTray) Window.AppWindow.Hide();
            else if (Window.AppWindow.Presenter is OverlappedPresenter presenter) presenter.Minimize();
        };
        Window.Activated += (_, e) =>
        {
            Foreground = e.WindowActivationState != WindowActivationState.Deactivated;
            if (Foreground && workspace.Hidden)
            {
                workspace.Show();
                Render();
            }
        };
        navigation.SelectedItem = navigation.MenuItems[0];
        RefreshPicker(selected);
        if (picker.SelectedItem is NativeProfile profile) Select(profile);
        Render();
    }

    internal void Restore()
    {
        if (stopping) return;
        Window.AppWindow.Show();
        if (Window.AppWindow.Presenter is OverlappedPresenter presenter) presenter.Restore();
        Window.Activate();
        workspace.Show();
        Render();
    }

    internal void OpenRoute(DesktopNotificationRoute route)
    {
        if (stopping) return;
        pendingRoute = Context?.Profile.Id == route.Profile ? route : null;
        if (pendingRoute is null) Go(new(Route.Overview));
        Restore();
    }

    private void Go(Destination destination)
    {
        workspace.Navigate(Context, destination);
        updating = true;
        navigation.SelectedItem = navigation.MenuItems.OfType<NavigationViewItem>()
            .FirstOrDefault(item => item.Tag is Route route && route == destination.Section);
        updating = false;
        if (destination.Resource is not null) _ = OpenHistory();
    }

    private async Task OpenHistory()
    {
        try { await workspace.LoadHistoryAsync(lifetime.Token); }
        catch (GatewayException) { }
        catch (OperationCanceledException) when (stopping) { }
    }

    internal async Task ShowServiceStatus()
    {
        Restore();
        var result = await ServiceController.Local.CallAsync(ServiceController.Operation.Status, lifetime.Token);
        if (stopping) return;
        try
        {
            await new ContentDialog { XamlRoot = navigation.XamlRoot, Title = "Local Service Status",
                Content = result.Message, CloseButtonText = "Close" }.ShowAsync();
        }
        catch (InvalidOperationException) { }
    }

    private void RunCompleted(string key)
    {
        if (!stopping && Context is { } context) app.SessionCompleted(this, context, key);
    }

    private void RefreshPicker(string? selected)
    {
        updating = true;
        var choices = app.Profiles.All.ToArray();
        picker.ItemsSource = choices;
        picker.SelectedItem = choices.FirstOrDefault(p => p.Id == selected);
        updating = false;
    }

    private void Select(NativeProfile profile, bool navigationOnly = false)
    {
        ClearLink();
        if (workspace.Context is { } old) { old.Changed -= Render; old.SessionCompleted -= RunCompleted; }
        pendingRoute = null;
        workspace.Navigate(null, workspace.Destination with { Resource = null });
        presentationError = null;
        try
        {
            _ = profile.GatewayUri();
            if (!navigationOnly) app.Profiles.Select(profile.Id);
            var context = app.Desktop.Activate(profile, navigationOnly);
            workspace.Navigate(context, workspace.Destination);
            context.Changed += Render;
            context.SessionCompleted += RunCompleted;
        }
        catch (NotSupportedException)
        { presentationError = profile.Transport == "fips" ? NativeProfile.FipsUnavailable : "This transport is unavailable on Windows."; }
        catch (Exception e) when (e is IOException or InvalidDataException or UnauthorizedAccessException)
        { presentationError = "Profile could not be activated."; }
        Render();
    }

    private async Task DisconnectAsync()
    {
        if (workspace.Context is not { } context) return;
        context.Changed -= Render; context.SessionCompleted -= RunCompleted;
        workspace.Navigate(null, workspace.Destination with { Resource = null });
        Render();
        await app.Desktop.DisconnectAsync(context.Profile.Id);
        RefreshPicker(null);
    }

    private async Task OnboardAsync()
    {
        using var wizard = new OnboardingController(app, lifetime.Token);
        var choice = await wizard.ShowAsync(navigation.XamlRoot);
        if (stopping) return;
        if (choice.Manual) await PairAsync(choice.Endpoint);
        else if (choice.Profile is { } profile) { RefreshPicker(profile.Id); Select(profile); }
    }

    private async Task PairAsync(string initialEndpoint)
    {
        try
        {
            var connectionType = new ComboBox { Header = "Transport", ItemsSource = new[] { "Local loopback", "Remote (TLS)" }, SelectedIndex = 0 };
            var endpoint = new TextBox { Header = "Gateway address", Text = initialEndpoint, PlaceholderText = "ws://127.0.0.1:18789/ws" };
            var code = new PasswordBox { Header = "Single-use setup code" };
            var fields = new StackPanel { Spacing = ShellStyle.SectionSpacing };
            fields.Children.Add(connectionType);
            fields.Children.Add(new TextBlock { Text = NativeProfile.FipsUnavailable, TextWrapping = TextWrapping.Wrap });
            fields.Children.Add(endpoint);
            fields.Children.Add(code);
            var cacheChoice = new ToggleSwitch { Header = "Allow Offline Storage", IsOn = false };
            fields.Children.Add(cacheChoice);
            fields.Children.Add(new TextBlock { Text = DesktopStorageLifecycle.Notice, TextWrapping = TextWrapping.Wrap });
            fields.Children.Add(new TextBlock { Text = "Pair only with a daemon you trust. Ask an authorized operator for a setup code.", TextWrapping = TextWrapping.Wrap });
            var dialog = new ContentDialog { Title = "Pair a daemon", Content = fields, PrimaryButtonText = "Pair", CloseButtonText = "Cancel", XamlRoot = navigation.XamlRoot };
            pairDialog = dialog;
            var result = await dialog.ShowAsync();
            pairDialog = null;
            if (result != ContentDialogResult.Primary || stopping) return;
            var binding = NativeProfile.Create(endpoint.Text.Trim(), connectionType.SelectedIndex == 1);
            var secret = code.Password;
            code.Password = "";
            using var timeout = CancellationTokenSource.CreateLinkedTokenSource(lifetime.Token);
            timeout.CancelAfter(TimeSpan.FromSeconds(30));
            try
            {
                await app.Pairing.RedeemAsync(binding, secret, timeout.Token);
                await app.Storage(binding).SetEnabledAsync(cacheChoice.IsOn);
                if (stopping) return;
                RefreshPicker(binding.Id);
                Select(binding);
            }
            catch (Exception e) when (e is GatewayException or System.Net.WebSockets.WebSocketException or OperationCanceledException)
            {
                presentationError = "Pairing was not confirmed. Do not reuse the code; ask the operator to check the pairing.";
                Render();
            }
        }
        finally { pairDialog = null; }
    }

    private void Render()
    {
        if (stopping) return;
        app.UpdateStatus(this);
        if (workspace.Hidden) return;
        var context = workspace.Context;
        if (pendingRoute is { } notificationRoute)
        {
            if (notificationRoute.Destination(context) is { } target)
            {
                pendingRoute = null;
                Go(target);
            }
            else if (context?.Status == "ready" &&
                (notificationRoute.Session is null || context.Sessions.ValueKind == JsonValueKind.Object ||
                 !context.AllowsDesktopRead(DesktopContract.Feature.Feature_sessions)))
            {
                pendingRoute = null;
                Go(new(Route.Overview));
            }
        }
        pendingEdits.Update(context);
        var ready = context?.Status == "ready";
        status.Text = ready ? "Connected" : "";
        status.Visibility = ready ? Visibility.Visible : Visibility.Collapsed;
        ShellStyle.Show(shellNotice, presentationError ?? (ready ? "" : context?.Status ?? "No active daemon. Select a profile or pair a daemon."));
        var route = workspace.Destination.Section;
        if (route != displayedRoute)
        {
            displayedRoute = route;
            heading.Text = route.ToString();
            pageScroll.ChangeView(null, 0, null, disableAnimation: true);
        }
        detail.Text = route switch
        {
            Route.Overview => context?.Approvals is { ValueKind: JsonValueKind.Array } approvals
                ? $"{approvals.GetArrayLength()} pending approvals" : "No current approval snapshot.",
            Route.Chat => context?.Status == "ready" ? "Select a session to read its history." : "Session history requires an active connection.",
            Route.Connections => "Pair, switch, or disconnect daemon profiles.",
            Route.Diagnostics => context is null ? "No active connection." : $"Gateway: {context.Status}",
            Route.Library when !app.WebEngineAvailable
                => "HTML content is unavailable on this system.",
            Route.Routines or Route.Library or Route.Workspace or Route.Capabilities or Route.Settings or Route.Tasks => "",
            _ => "This workspace page is not yet available."
        };
        if (route == Route.Overview && context is { Status: "ready", Connection: { } inboxConnection })
        {
            if (inbox?.Matches(context) != true)
            {
                inbox?.Dispose();
                inbox = new InboxPage(context, inboxConnection);
                inboxHost.Content = inbox.View;
            }
            inbox.Update();
        }
        else
        {
            inbox?.Dispose();
            inbox = null;
            inboxHost.Content = null;
        }
        if (route == Route.Diagnostics)
            detail.Text += app.WebEngineAvailable ? "\nHTML engine: Installed" : "\nHTML engine: Unavailable";
        connections.Show(context, route == Route.Connections);
        if ((route is Route.Settings or Route.Chat) && context?.Status == "ready" && context.Connection is { } owner)
        {
            if (tenancyPage?.Current != true)
            {
                ClearTenancy();
                tenancyPage = new TenancyPage(context, owner, workspace, (key, agent) =>
                {
                    workspace.Navigate(context, new(Route.Chat, key), agent);
                    Render();
                    _ = ReloadCreatedSession(context);
                });
                tenancyHost.Content = route == Route.Settings
                    ? ShellStyle.Section("Daemon account", tenancyPage.Content, "Identity, access and roles")
                    : tenancyPage.Content;
                _ = tenancyPage.Refresh();
            }
        }
        else ClearTenancy();
        if (route == Route.Settings)
        {
            if (settingsPage?.Matches(context) != true)
            {
                ClearManagement();
                settingsPage = new SettingsPage(context, app.OnboardingMetadata);
                management.Content = settingsPage.Content;
                settingsPage.Start();
            }
            else settingsPage.Update();
        }
        else if (route == Route.Capabilities)
        {
            if (capabilitiesPage?.Matches(context) != true)
            {
                ClearManagement();
                capabilitiesPage = new CapabilitiesPage(context, Window);
                management.Content = capabilitiesPage.Content;
                _ = capabilitiesPage.Refresh();
            }
            else capabilitiesPage.Update();
        }
        else if (route == Route.Tasks && context is not null)
        {
            if (tasksPage?.Matches(context) != true)
            {
                ClearManagement();
                tasksPage = new TasksPage(context, taskOrders.GetValue(context, _ => new()));
                management.Content = tasksPage.Content;
            }
            tasksPage.Update();
        }
        else if (route is Route.Routines or Route.Library or Route.Overview or Route.Diagnostics or Route.Workspace)
        {
            if (managementPage?.Matches(context, route) != true)
            {
                ClearManagement();
                managementPage = new ManagementPage(context, route, Window);
                if (route == Route.Library) libraryManagement.Content = managementPage.LibraryContent ?? managementPage.Content;
                else management.Content = managementPage.Content;
                managementPage.Start();
            }
            else managementPage.Update();
        }
        else ClearManagement();
        management.Visibility = management.Content is null ? Visibility.Collapsed : Visibility.Visible;
        tenancyHost.Visibility = tenancyHost.Content is null ? Visibility.Collapsed : Visibility.Visible;
        inboxHost.Visibility = inboxHost.Content is null ? Visibility.Collapsed : Visibility.Visible;
        var library = route == Route.Library;
        libraryManagement.Visibility = library ? Visibility.Visible : Visibility.Collapsed;
        workspaceHeader.Height = library ? GridLength.Auto : new GridLength(1, GridUnitType.Star);
        workspaceBody.RowDefinitions[1].Height = library ? new GridLength(1, GridUnitType.Star) : GridLength.Auto;
        var showChat = route == Route.Chat && context is not null && (context.Connection is not null || context.SessionsSaved);
        chatTabs.Visibility = route == Route.Chat ? Visibility.Visible : Visibility.Collapsed;
        BindSessionChanges(route == Route.Chat && context?.Status == "ready" ? context.Connection : null);
        if (route == Route.Chat && (context?.SessionsSaved == true || workspace.HistorySaved)) detail.Text = "Saved / Offline";
        detail.Visibility = detail.Text.Length == 0 ? Visibility.Collapsed : Visibility.Visible;
        older.Visibility = showChat && workspace.HasOlder ? Visibility.Visible : Visibility.Collapsed;
        sessions.Visibility = showChat ? Visibility.Visible : Visibility.Collapsed;
        transcript.Visibility = showChat ? Visibility.Visible : Visibility.Collapsed;
        chatTalk.Visibility = showChat && TalkRelay.Available(Context?.Connection) ? Visibility.Visible : Visibility.Collapsed;
        updating = true;
        RenderOutbox(context, route);
        if (draft.Text != workspace.Draft) draft.Text = workspace.Draft;
        composer.Visibility = route == Route.Chat && workspace.Destination.Resource is not null &&
            (showChat || workspace.CanSend) ? Visibility.Visible : Visibility.Collapsed;
        send.IsEnabled = !sending && workspace.CanSend && !string.IsNullOrWhiteSpace(draft.Text);
        chatControls.Visibility = workspace.CanEditChatControls ? Visibility.Visible : Visibility.Collapsed;
        chatControls.IsEnabled = !sending;
        attach.Visibility = workspace.CanAttach ? Visibility.Visible : Visibility.Collapsed;
        attach.IsEnabled = !sending && !string.IsNullOrWhiteSpace(draft.Text);
        steer.Visibility = workspace.SteeringRun is not null ? Visibility.Visible : Visibility.Collapsed;
        steer.IsEnabled = !sending && !string.IsNullOrWhiteSpace(draft.Text);
        wakeSection.Visibility = route == Route.Settings ? Visibility.Visible : Visibility.Collapsed;
        RenderWake();
        storageSection.Visibility = route == Route.Settings && context?.Storage is not null ? Visibility.Visible : Visibility.Collapsed;
        offline.IsOn = context?.Storage?.Enabled ?? false;
        sessions.ItemsSource = showChat && context!.Sessions.TryObjectProperty("sessions", out var rows) && rows.ValueKind == JsonValueKind.Array
            ? rows.EnumerateArray().Select(row => row.Text("key")).OfType<string>().Distinct().ToArray() : Array.Empty<string>();
        sessions.SelectedItem = workspace.Destination.Resource;
        var history = workspace.History;
        var rowsForTimeline = showChat && (history.TryObjectProperty("messages", out var items) || history.TryObjectProperty("entries", out items)) &&
            items.ValueKind == JsonValueKind.Array ? items.EnumerateArray()
                .Select(TimelineEntry).OfType<TimelineRow>().ToArray() : [];
        UpdateTimeline(rowsForTimeline);
        var chatSession = showChat ? workspace.Destination.Resource : null;
        var reasoning = chatSession is not null ? context!.ReasoningFor(chatSession) : null;
        if (reasoning?.Run != reasoningRun || toolPresentation != workspace.PresentationRevision) reasoningCard.IsExpanded = false;
        reasoningRun = reasoning?.Run;
        reasoningCard.Visibility = reasoning is null ? Visibility.Collapsed : Visibility.Visible;
        ((TextBlock)reasoningCard.Content).Text = reasoning?.Text ?? "";
        RenderTools(chatSession is not null ? context!.ToolActivityFor(chatSession) : []);
        latest.Visibility = showChat && timelineRows.Count != 0 && !followLatest ? Visibility.Visible : Visibility.Collapsed;
        updating = false;
    }

    private void BindSessionChanges(IOperatorConnection? owner)
    {
        var session = workspace.Destination.Resource;
        (IOperatorConnection Owner, string Session, long Presentation)? selection =
            owner is not null && session is not null && WorkspaceReview.Allows(owner, ReviewRead.SessionFiles)
                ? (owner, session, workspace.PresentationRevision) : null;
        if (changesBinding == selection) return;
        changesBinding = selection;
        changesLoaded = false;
        chatTabs.SelectedItem = conversationTab;
        changesPanel.Children.Clear();
        if (selection is not null && !chatTabs.Items.Contains(changesTab)) chatTabs.Items.Add(changesTab);
        if (selection is null) chatTabs.Items.Remove(changesTab);
    }

    private void LoadSessionChanges()
    {
        if (!ReferenceEquals(chatTabs.SelectedItem, changesTab) || changesLoaded || changesBinding is not { } binding) return;
        changesLoaded = true;
        new SessionChanges(changesPanel, binding.Owner, binding.Session, lifetime.Token,
            () => !stopping && changesBinding == binding && ReferenceEquals(workspace.Context?.Connection, binding.Owner)
                && workspace.PresentationRevision == binding.Presentation).Start();
    }

    private void RenderTools(IReadOnlyList<ToolCard> rows)
    {
        if (toolPresentation != workspace.PresentationRevision)
        {
            toolPresentation = workspace.PresentationRevision;
            visibleTools.Clear();
            toolCards.Children.Clear();
        }
        var unseen = visibleTools.Keys.ToHashSet();
        foreach (var card in rows)
        {
            var key = (card.Turn, card.Call);
            if (!visibleTools.TryGetValue(key, out var expander))
            {
                expander = new Expander { Content = new TextBlock { TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true } };
                visibleTools.Add(key, expander);
                toolCards.Children.Add(expander);
            }
            unseen.Remove(key);
            expander.Header = $"{card.Name} — {card.Status}";
            ((TextBlock)expander.Content).Text = card.Detail ?? card.Status;
        }
        foreach (var key in unseen)
        {
            toolCards.Children.Remove(visibleTools[key]);
            visibleTools.Remove(key);
        }
    }

    private static TimelineRow? TimelineEntry(JsonElement row)
    {
        var role = row.Text("role");
        var value = role == "tool" && row.TryObjectProperty("meta", out var meta) ? meta.Text("tool_call_id") :
            role == "tool" ? null : row.Text("text");
        if (value is not { Length: > 0 } text) return null;
        var title = role switch { "assistant" => "Assistant", "user" => "You", "tool" => "Tool result", _ => "Message" };
        return new(row.Text("entry_id"), $"{title}\n{text}");
    }

    private static ScrollViewer? FindScrollViewer(DependencyObject element)
    {
        for (var i = 0; i < VisualTreeHelper.GetChildrenCount(element); i++)
        {
            var child = VisualTreeHelper.GetChild(element, i);
            if (child is ScrollViewer viewer) return viewer;
            if (FindScrollViewer(child) is { } nested) return nested;
        }
        return null;
    }

    private void TimelineScrolled(object? sender, ScrollViewerViewChangedEventArgs args)
    {
        if (transcriptScroll is not { } scroll || transcript.Visibility != Visibility.Visible) return;
        followLatest = scroll.ScrollableHeight - scroll.VerticalOffset <= 24;
        latest.Visibility = followLatest ? Visibility.Collapsed : Visibility.Visible;
    }

    private void JumpToLatest()
    {
        if (timelineRows.Count != 0) transcript.ScrollIntoView(timelineRows[^1]);
        latest.Visibility = Visibility.Collapsed;
    }

    private void UpdateTimeline(TimelineRow[] rows)
    {
        if (timelinePresentation != workspace.PresentationRevision)
        {
            timelinePresentation = workspace.PresentationRevision;
            timelineRows.Clear();
            followLatest = true;
        }
        var old = timelineRows.Count;
        var overlap = Math.Min(old, rows.Length);
        var prefix = 0;
        var suffix = 0;
        while (suffix < overlap && timelineRows[old - suffix - 1] == rows[rows.Length - suffix - 1]) suffix++;
        while (prefix < overlap - suffix && timelineRows[prefix] == rows[prefix]) prefix++;
        if (old == prefix + suffix && rows.Length == old) return;
        var shouldFollow = followLatest;
        for (var i = old - suffix - 1; i >= prefix; i--) timelineRows.RemoveAt(i);
        for (var i = prefix; i < rows.Length - suffix; i++) timelineRows.Insert(i, rows[i]);
        if (shouldFollow) JumpToLatest();
    }

    private void RenderOutbox(DaemonContext? context, Route route)
    {
        outbox.Children.Clear();
        if (route != Route.Chat || context is null || workspace.Destination.Resource is not { } session) return;
        foreach (var row in context.OutboxRows.Where(row => row.Session == session))
        {
            var item = new StackPanel { Spacing = 4 };
            item.Children.Add(new TextBlock { Text = row.Status });
            item.Children.Add(new TextBlock { Text = row.Text, TextWrapping = TextWrapping.Wrap });
            var actions = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8 };
            void Add(string title, OutboxRowAction action)
            {
                var button = new Button { Content = title };
                button.Click += async (_, _) => await ActOnOutboxAsync(context, row, action);
                actions.Children.Add(button);
            }
            if (row.CanEdit) Add("Edit", OutboxRowAction.Edit);
            if (row.CanCopy) Add("Copy to draft", OutboxRowAction.CopyToDraft);
            if (row.CanDismiss) Add("Dismiss", OutboxRowAction.Dismiss);
            item.Children.Add(actions);
            outbox.Children.Add(item);
        }
    }

    private async Task ActOnOutboxAsync(DaemonContext owner, OutboxItem row, OutboxRowAction action)
    {
        if (stopping || outboxDialog is not null || workspace.Context != owner || workspace.Destination.Resource != row.Session) return;
        var epoch = workspace.PresentationRevision;
        var generation = owner.Generation;
        bool Current() => !stopping && epoch == workspace.PresentationRevision && owner == workspace.Context &&
            generation == owner.Generation;
        var originalDraft = draft.Text;
        var editor = new TextBox { Header = "Queued message", Text = row.Text, AcceptsReturn = true };
        var dialog = new ContentDialog
        {
            Title = action switch
            {
                OutboxRowAction.Edit => "Edit queued message",
                OutboxRowAction.Dismiss => "Dismiss outbox message?",
                _ => "Copy to draft?"
            },
            Content = action == OutboxRowAction.Edit ? editor : new TextBlock
            {
                Text = action == OutboxRowAction.Dismiss ?
                    "This removes the local outbox entry. It cannot undo a message that already reached the daemon." :
                    DesktopStorageLifecycle.DuplicateWarning,
                TextWrapping = TextWrapping.Wrap
            },
            PrimaryButtonText = action switch
            {
                OutboxRowAction.Edit => "Save edit",
                OutboxRowAction.Dismiss => "Dismiss",
                _ => "Copy to draft"
            },
            CloseButtonText = "Cancel",
            XamlRoot = navigation.XamlRoot
        };
        outboxDialog = dialog;
        try
        {
            if (await dialog.ShowAsync() != ContentDialogResult.Primary || !Current()) return;
            var result = await owner.OutboxActionAsync(row.Session, row.Id, action, editor.Text);
            if (!Current()) return;
            if (!result.Applied) presentationError = "This action no longer applies to the message.";
            else if (result.Draft is { } copy && draft.Text == originalDraft)
            {
                draft.Text = copy;
                draft.Focus(FocusState.Programmatic);
            }
        }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException or InvalidOperationException or
            OperationCanceledException or Microsoft.Data.Sqlite.SqliteException or System.Security.Cryptography.CryptographicException)
        {
            if (Current()) presentationError = "Could not update the outbox message.";
        }
        finally { outboxDialog = null; Render(); }
    }

    private async Task ReloadCreatedSession(DaemonContext context)
    {
        try
        {
            await context.RefreshSessionsAsync(lifetime.Token);
            if (workspace.Context == context) await workspace.LoadHistoryAsync(lifetime.Token);
        }
        catch (Exception e) when (e is GatewayException or OperationCanceledException)
        {
            if (workspace.Context == context) presentationError = "Could not refresh the session.";
        }
        Render();
    }

    private void ClearTenancy()
    {
        tenancyPage?.Dispose();
        tenancyPage = null;
        tenancyHost.Content = null;
    }

    private void ClearManagement()
    {
        settingsPage?.Dispose();
        settingsPage = null;
        capabilitiesPage?.Dispose();
        capabilitiesPage = null;
        managementPage?.Dispose();
        managementPage = null;
        tasksPage?.Dispose();
        tasksPage = null;
        management.Content = null;
        libraryManagement.Content = null;
    }

    public async Task DrainPairingAsync()
    {
        try { if (pairing is not null) await pairing; }
        catch (Exception e) when (e is IOException or InvalidDataException or UnauthorizedAccessException or
            System.Security.Cryptography.CryptographicException)
        {
            // The originating command owns the error presentation.
        }
    }

    public void Stop()
    {
        stopping = true;
        ClearLink();
        entryDialog?.Hide();
        pendingEdits.Dispose();
        pairDialog?.Hide();
        outboxDialog?.Hide();
        inbox?.Dispose();
        inbox = null;
        connections.Show(null, false);
        ClearTenancy();
        ClearManagement();
        if (workspace.Context is { } owner) { owner.Changed -= Render; owner.SessionCompleted -= RunCompleted; }
        workspace.Hide();
        lifetime.Cancel();
    }
}

internal static class ShellJson
{
    internal static bool TryObjectProperty(this JsonElement e, string name, out JsonElement value)
    {
        value = default;
        return e.ValueKind == JsonValueKind.Object && e.TryGetProperty(name, out value);
    }

    internal static string? Text(this JsonElement e, string name) =>
        e.TryObjectProperty(name, out var value) && value.ValueKind == JsonValueKind.String ? value.GetString() : null;
}
