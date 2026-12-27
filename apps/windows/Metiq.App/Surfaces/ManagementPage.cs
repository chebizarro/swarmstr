using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class ManagementPage : IDisposable
{
    private sealed class Panel
    {
        internal readonly StackPanel Root = new() { Spacing = 6 };
        internal readonly StackPanel Rows = new() { Spacing = 4 };
        internal readonly TextBlock Status = Text("");
        internal readonly InfoBar Notice = ShellStyle.Status();
        internal void ShowStatus(string value)
        {
            Status.Text = value;
            Status.Visibility = value.Length == 0 ? Visibility.Collapsed : Visibility.Visible;
        }
        internal Border? Card;
        internal FrameworkElement View => Card is { } card ? card : Root;
        internal bool Pending, Dirty;
    }

    private readonly DaemonContext? context;
    private readonly IOperatorConnection? connection;
    private readonly CancellationTokenSource lifetime = new();
    private readonly Dictionary<ManagementOperation, Panel> panels = [];
    private readonly Button run = new() { Content = "Run now…", IsEnabled = false };
    private ContentDialog? confirmation;
    internal FrameworkElement? LibraryContent { get; private set; }
    private MemoryPage? memory;
    private MemorySyncPage? memorySync;
    private readonly Window window;
    private readonly Grid dashboard = new() { ColumnSpacing = 12, RowSpacing = 12 };
    private readonly TextBlock approvalSummary = Text("");
    private StackPanel? approvalsCard;
    private ContentControl? approvalView;
    private WorkspacePage? workspacePage;
    private readonly Button save = new() { Content = "Save artifact…", IsEnabled = false };
    private readonly Button cancelSave = new() { Content = "Cancel download", Visibility = Visibility.Collapsed };
    private readonly TextBlock saveStatus = Text("");
    private CancellationTokenSource? download;
    private string? selected;
    private long memoryRevision;
    private long cronRevision, healthRevision, canvasRevision;
    private readonly CanvasLibrary? canvases;
    private bool disposed;
    internal StackPanel Content { get; } = new() { Spacing = 12 };
    internal Route Route { get; }
    internal long Generation { get; }
    internal bool Matches(DaemonContext? owner, Route route) =>
        ReferenceEquals(context, owner) && Generation == (owner?.Generation ?? 0) &&
        ReferenceEquals(connection, Ready(owner)) && Route == route;

    private static IOperatorConnection? Ready(DaemonContext? owner) =>
        owner?.Status == "ready" ? owner.Connection : null;

    internal ManagementPage(DaemonContext? context, Route route, Window window, ContentControl? approvals = null)
    {
        this.context = context;
        this.window = window;
        Route = route;
        Generation = context?.Generation ?? 0;
        connection = Ready(context);
        cronRevision = context?.CronRevision ?? 0;
        healthRevision = context?.HealthRevision ?? 0;
        switch (route)
        {
            case Route.Routines:
                Add(ManagementOperation.Jobs, "Scheduled jobs");
                Add(ManagementOperation.History, "Run history", false);
                run.Click += async (_, _) => await ConfirmRunAsync();
                Content.Children.Add(run);
                Add(ManagementOperation.Run, "Manual run", false);
                break;
            case Route.Library:
                canvasRevision = context?.CanvasRevision ?? 0;
                canvases = new CanvasLibrary(connection, lifetime.Token, () => !disposed && Matches(context, Route));
                canvases.Attach(Content);
                Add(ManagementOperation.Artifacts, "Artifacts");
                Add(ManagementOperation.Artifact, "Artifact details", false);
                save.Click += async (_, _) => await SaveArtifactAsync();
                cancelSave.Click += (_, _) => download?.Cancel();
                var actions = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8 };
                actions.Children.Add(save);
                actions.Children.Add(cancelSave);
                Content.Children.Add(actions);
                Content.Children.Add(saveStatus);
                Add(ManagementOperation.Preview, "Preview", false);
                AddMemoryTab();
                break;
            case Route.Overview:
                Add(ManagementOperation.Health, "Daemon health");
                Add(ManagementOperation.Status, "Daemon status");
                Add(ManagementOperation.Usage, "Usage");
                approvalView = approvals;
                approvalsCard = new StackPanel { Spacing = 8, Children = { ShellStyle.Heading("Pending approvals"), approvalSummary } };
                if (approvals is not null) approvalsCard.Children.Add(approvals);
                dashboard.Children.Add(ShellStyle.Card(approvalsCard));
                dashboard.SizeChanged += (_, args) => LayoutDashboard(args.NewSize.Width >= 500);
                LayoutDashboard(false);
                Content.Children.Add(dashboard);
                UpdateApprovalSummary();
                break;
            case Route.Diagnostics:
                Add(ManagementOperation.Doctor, "Daemon checks");
                break;
        }
    }

    private void AddMemoryTab()
    {
        var showMemory = MemoryBrowser.Controls.Any(method => MemoryBrowser.Allows(connection, method));
        var showSync = context is not null && connection is not null && MemorySyncCeremony.SurfaceAvailable(connection);
        if (!showMemory && !showSync)
        {
            LibraryContent = LibraryScroll(Content, "Library content");
            return;
        }
        var artifacts = new StackPanel { Spacing = Content.Spacing };
        foreach (var child in Content.Children.ToArray())
        {
            Content.Children.Remove(child);
            artifacts.Children.Add(child);
        }
        var pivot = new Pivot();
        AutomationProperties.SetName(pivot, "Library views");
        pivot.Items.Add(new PivotItem { Header = "Artifacts", Content = LibraryScroll(artifacts, "Library artifacts") });
        if (showMemory)
        {
            var browser = new MemoryPage(connection, lifetime.Token, () => !disposed && Matches(context, Route));
            memory = browser;
            browser.Start();
            var tab = new PivotItem { Header = "Memory", Content = browser.Content };
            pivot.Items.Add(tab);
            pivot.SelectionChanged += (_, _) =>
            {
                if (ReferenceEquals(pivot.SelectedItem, tab)) browser.Activate();
                else browser.Reset();
            };
        }
        if (showSync)
        {
            var sync = new MemorySyncPage(context!, connection!, lifetime.Token, () => !disposed && Matches(context, Route), window);
            memorySync = sync;
            var tab = new PivotItem { Header = "Memory sync", Content = LibraryScroll(sync.Content, "Memory sync details") };
            pivot.Items.Add(tab);
            pivot.SelectionChanged += async (_, _) =>
            {
                if (ReferenceEquals(pivot.SelectedItem, tab)) await sync.Refresh();
                else sync.ClearInputs();
            };
        }
        LibraryContent = pivot;
    }

    private static ScrollViewer LibraryScroll(UIElement content, string name)
    {
        var view = new ScrollViewer { Content = content };
        AutomationProperties.SetName(view, name);
        return view;
    }

    private static TextBlock Text(string value) =>
        new() { Text = value, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };

    private void Add(ManagementOperation operation, string title, bool visible = true)
    {
        var panel = new Panel();
        panels.Add(operation, panel);
        AutomationProperties.SetLiveSetting(panel.Status, AutomationLiveSetting.Polite);
        panel.Root.Children.Add(ShellStyle.Heading(title));
        panel.ShowStatus("");
        panel.Root.Children.Add(panel.Notice);
        panel.Root.Children.Add(panel.Status);
        panel.Root.Children.Add(panel.Rows);
        panel.Card = ShellStyle.Card(panel.Root);
        panel.View.Visibility = visible ? Visibility.Visible : Visibility.Collapsed;
        (Route == Route.Overview ? dashboard.Children : Content.Children).Add(panel.View);
    }

    internal void Start()
    {
        if (canvases is not null) _ = canvases.RefreshAsync();
        if (Route == Route.Workspace)
        {
            workspacePage = new WorkspacePage(Content, connection, lifetime.Token, () => !disposed && Matches(context, Route), context?.Profile.Endpoint);
            workspacePage.Start();
        }
        foreach (var (operation, panel) in panels)
            if (panel.View.Visibility == Visibility.Visible) _ = LoadAsync(operation);
    }

    internal void Update()
    {
        if (!Matches(context, Route) || context is null) return;
        if (Route == Route.Overview) UpdateApprovalSummary();
        if (memoryRevision != context.MemoryRevision)
        {
            memoryRevision = context.MemoryRevision;
            memory?.Invalidate();
        }
        if (canvases is not null && canvasRevision != context.CanvasRevision)
        {
            canvasRevision = context.CanvasRevision;
            _ = canvases.RefreshAsync();
        }
        if (Route == Route.Routines && cronRevision != context.CronRevision)
        {
            cronRevision = context.CronRevision;
            _ = LoadAsync(ManagementOperation.Jobs);
            if (selected is not null) _ = LoadAsync(ManagementOperation.History);
        }
        if (Route == Route.Overview && healthRevision != context.HealthRevision)
        {
            healthRevision = context.HealthRevision;
            _ = LoadAsync(ManagementOperation.Health);
            _ = LoadAsync(ManagementOperation.Status);
        }
    }

    internal bool CanRefresh => connection is not null && (canvases is not null || workspacePage?.CanRefresh == true ||
        panels.Keys.Any(op => op != ManagementOperation.Run && Management.Availability(connection, op) == ManagementAvailability.Available));

    internal Task RefreshAsync()
    {
        var reads = panels.Where(entry => entry.Key is not (ManagementOperation.Run or ManagementOperation.Preview) &&
                entry.Value.View.Visibility == Visibility.Visible).Select(entry => LoadAsync(entry.Key)).ToList();
        if (canvases is not null) reads.Add(canvases.RefreshAsync());
        if (workspacePage?.CanRefresh == true) reads.Add(workspacePage.RefreshAsync());
        return Task.WhenAll(reads);
    }

    private void UpdateApprovalSummary()
    {
        approvalSummary.Text = "No current approval snapshot.";
        approvalSummary.Visibility = approvalView?.Content is null ? Visibility.Visible : Visibility.Collapsed;
    }

    private void LayoutDashboard(bool wide)
    {
        var columns = wide ? 2 : 1;
        dashboard.RowDefinitions.Clear();
        dashboard.ColumnDefinitions.Clear();
        for (var i = 0; i < columns; i++) dashboard.ColumnDefinitions.Add(new ColumnDefinition());
        for (var i = 0; i < dashboard.Children.Count; i++)
        {
            if (i % columns == 0) dashboard.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
            if (dashboard.Children[i] is FrameworkElement card)
            {
                Grid.SetRow(card, i / columns);
                Grid.SetColumn(card, i % columns);
            }
        }
    }

    private void UpdateRun() => run.IsEnabled = !disposed && selected is not null &&
        panels.TryGetValue(ManagementOperation.Run, out var panel) && !panel.Pending &&
        Management.Availability(connection, ManagementOperation.Run) == ManagementAvailability.Available;

    private async Task ConfirmRunAsync()
    {
        if (selected is not { } id || !run.IsEnabled || confirmation is not null || Content.XamlRoot is null) return;
        confirmation = new ContentDialog
        {
            XamlRoot = Content.XamlRoot, Title = $"Run {id} now?",
            Content = Text("This starts the job immediately and may change data or contact external services."),
            PrimaryButtonText = "Run now", CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close
        };
        ContentDialogResult decision;
        try { decision = await confirmation.ShowAsync(); }
        finally { confirmation = null; }
        if (!disposed && Matches(context, Route) && selected == id && decision == ContentDialogResult.Primary)
        {
            panels[ManagementOperation.Run].View.Visibility = Visibility.Visible;
            await LoadAsync(ManagementOperation.Run);
        }
    }

    private async Task SelectAsync(string id)
    {
        download?.Cancel();
        saveStatus.Text = "";
        selected = id;
        UpdateSave();
        var op = Route == Route.Routines ? ManagementOperation.History : ManagementOperation.Artifact;
        panels[op].Rows.Children.Clear();
        panels[op].View.Visibility = Visibility.Visible;
        if (Route == Route.Library)
        {
            panels[ManagementOperation.Preview].Rows.Children.Clear();
            panels[ManagementOperation.Preview].View.Visibility = Visibility.Collapsed;
        }
        UpdateRun();
        await LoadAsync(op);
    }

    private void UpdateSave()
    {
        save.IsEnabled = !disposed && download is null && selected is not null &&
            Matches(context, Route) && Management.Availability(connection, ManagementOperation.Preview) == ManagementAvailability.Available;
    }

    private async Task SaveArtifactAsync()
    {
        if (!save.IsEnabled || selected is not { } artifact || connection is not { } owner) return;
        using var operation = CancellationTokenSource.CreateLinkedTokenSource(lifetime.Token);
        download = operation;
        bool Current() => !disposed && !operation.IsCancellationRequested && selected == artifact && Matches(context, Route);
        cancelSave.Visibility = Visibility.Visible;
        saveStatus.Text = "Downloading…";
        UpdateSave();
        string? staged = null;
        try
        {
            var data = await Management.DownloadArtifactAsync(owner, artifact, operation.Token);
            if (!Current()) return;
            var path = ArtifactSaveDialog.SelectPath(WinRT.Interop.WindowNative.GetWindowHandle(window));
            if (string.IsNullOrEmpty(path) || !Current()) return;
            var temporary = Path.Combine(Path.GetDirectoryName(path)!, $".metiq-download-{Guid.NewGuid():N}");
            await using (var file = new FileStream(temporary, FileMode.CreateNew, FileAccess.Write, FileShare.None, 81920, useAsync: true))
            {
                staged = temporary; // Own the name only after CreateNew succeeds.
                await file.WriteAsync(data, operation.Token);
            }
            if (!Current()) return;
            File.Move(temporary, path, overwrite: true);
            staged = null;
            saveStatus.Text = "Artifact saved.";
        }
        catch (OperationCanceledException) when (operation.IsCancellationRequested) { }
        catch (GatewayException e) { if (Current()) saveStatus.Text = Management.ErrorText(e); }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException or System.Runtime.InteropServices.COMException)
        { if (Current()) saveStatus.Text = "Could not save the artifact."; }
        finally
        {
            if (staged is not null)
                try { File.Delete(staged); } catch (Exception e) when (e is IOException or UnauthorizedAccessException)
                { if (!disposed) saveStatus.Text = "Could not remove the temporary download file."; }
            download = null;
            if (!disposed)
            {
                if (saveStatus.Text == "Downloading…") saveStatus.Text = "";
                cancelSave.Visibility = Visibility.Collapsed;
                UpdateSave();
            }
        }
    }

    private async Task LoadAsync(ManagementOperation operation)
    {
        var panel = panels[operation];
        if (disposed || !Matches(context, Route) || panel.View.Visibility != Visibility.Visible) return;
        if (panel.Pending) { if (operation != ManagementOperation.Run) panel.Dirty = true; return; }
        var id = operation is ManagementOperation.History or ManagementOperation.Run or
            ManagementOperation.Artifact or ManagementOperation.Preview ? selected : null;
        var grant = Management.Availability(connection, operation);
        if (grant != ManagementAvailability.Available || connection is null)
        {
            panel.Rows.Children.Clear();
            panel.ShowStatus("");
            ShellStyle.Show(panel.Notice, grant == ManagementAvailability.Denied ? "Permission denied." :
                connection is null ? "Connect to a daemon to continue." : "This daemon does not expose this feature.");
            return;
        }
        panel.Pending = true;
        ShellStyle.Show(panel.Notice, "");
        panel.ShowStatus("Loading…");
        UpdateRun();
        try
        {
            var result = operation == ManagementOperation.Run
                ? await context!.RunRoutineAsync(id!, lifetime.Token)
                : await Management.ReadAsync(connection, operation, id, lifetime.Token);
            if (disposed || !Matches(context, Route) || (id is not null && id != selected)) return;
            RenderRows(operation, panel, result);
            if (operation == ManagementOperation.Artifact)
            {
                panels[ManagementOperation.Preview].View.Visibility = result.Previewable ? Visibility.Visible : Visibility.Collapsed;
                if (result.Previewable) await LoadAsync(ManagementOperation.Preview);
            }
        }
        catch (OperationCanceledException) when (disposed) { }
        catch (GatewayException error)
        {
            if (disposed || !Matches(context, Route) || (id is not null && id != selected)) return;
            panel.Rows.Children.Clear();
            panel.ShowStatus("");
            ShellStyle.Show(panel.Notice, operation == ManagementOperation.Run && Management.ErrorText(error) != "The daemon denied access."
                ? "Run not confirmed. Check history before trying again." : Management.ErrorText(error), InfoBarSeverity.Warning);
        }
        finally
        {
            panel.Pending = false;
            if (!disposed && Matches(context, Route))
            {
                UpdateRun();
                if (panel.Dirty) { panel.Dirty = false; _ = LoadAsync(operation); }
                if (operation == ManagementOperation.Run) _ = LoadAsync(ManagementOperation.History);
            }
        }
    }

    private void RenderRows(ManagementOperation operation, Panel panel, ManagementResult result)
    {
        panel.Rows.Children.Clear();
        panel.ShowStatus(result.Fields.Count == 0 ? "No results." : "");
        foreach (var row in result.Fields)
        {
            if (operation == ManagementOperation.Preview && result.Html)
            {
                var id = selected;
                panel.Rows.Children.Add(CanvasContent.StaticHtml(row.Text, () => !disposed && Matches(context, Route) && id == selected));
            }
            else if (operation is ManagementOperation.Jobs or ManagementOperation.Artifacts)
            {
                var verb = operation == ManagementOperation.Jobs ? "View run history" : "Open artifact";
                var label = new TextBlock { Text = $"{row.Id}: {row.Text}", TextWrapping = TextWrapping.Wrap };
                var button = new Button { Content = label, HorizontalAlignment = HorizontalAlignment.Stretch,
                    HorizontalContentAlignment = HorizontalAlignment.Left };
                AutomationProperties.SetName(button, $"{verb}: {row.Id}: {row.Text}");
                ToolTipService.SetToolTip(button, verb);
                button.Click += async (_, _) => await SelectAsync(row.Id);
                panel.Rows.Children.Add(button);
            }
            else panel.Rows.Children.Add(Text($"{row.Id}: {row.Text}"));
        }
        if (operation == ManagementOperation.Jobs && selected is not null && !result.Fields.Any(row => row.Id == selected))
        {
            selected = null;
            panels[ManagementOperation.History].View.Visibility = Visibility.Collapsed;
            panels[ManagementOperation.Run].View.Visibility = Visibility.Collapsed;
        }
    }

    public void Dispose()
    {
        disposed = true;
        if (approvalView is not null) approvalsCard?.Children.Remove(approvalView);
        memory?.Reset();
        memorySync?.Dispose();
        confirmation?.Hide();
        lifetime.Cancel();
        lifetime.Dispose();
    }
}
