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
        internal readonly Button Refresh = new() { Content = "Refresh" };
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

    internal ManagementPage(DaemonContext? context, Route route, Window window)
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
                break;
            case Route.Diagnostics:
                Add(ManagementOperation.Doctor, "Daemon checks");
                break;
        }
    }

    private void AddMemoryTab()
    {
        var showMemory = MemoryBrowser.Controls.Any(method => MemoryBrowser.Allows(connection, method));
        var showSync = context is not null && connection?.Allows("memory.sync.status") == true;
        if (!showMemory && !showSync)
        {
            LibraryContent = new ScrollViewer { Content = Content };
            return;
        }
        var artifacts = new StackPanel { Spacing = Content.Spacing };
        foreach (var child in Content.Children.ToArray())
        {
            Content.Children.Remove(child);
            artifacts.Children.Add(child);
        }
        var pivot = new Pivot();
        pivot.Items.Add(new PivotItem { Header = "Artifacts", Content = new ScrollViewer { Content = artifacts } });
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
            var tab = new PivotItem { Header = "Memory sync", Content = new ScrollViewer { Content = sync.Content } };
            pivot.Items.Add(tab);
            pivot.SelectionChanged += async (_, _) =>
            {
                if (ReferenceEquals(pivot.SelectedItem, tab)) await sync.Refresh();
                else sync.ClearInputs();
            };
        }
        LibraryContent = pivot;
    }

    private static TextBlock Text(string value) =>
        new() { Text = value, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };

    private void Add(ManagementOperation operation, string title, bool visible = true)
    {
        var panel = new Panel();
        panels.Add(operation, panel);
        var heading = Text(title);
        heading.FontSize = 17;
        AutomationProperties.SetHeadingLevel(heading, AutomationHeadingLevel.Level2);
        AutomationProperties.SetLiveSetting(panel.Status, AutomationLiveSetting.Polite);
        panel.Root.Children.Add(heading);
        if (operation != ManagementOperation.Run)
        {
            AutomationProperties.SetName(panel.Refresh, $"Refresh {title}");
            panel.Refresh.Click += async (_, _) => await LoadAsync(operation);
            panel.Root.Children.Add(panel.Refresh);
        }
        panel.Root.Children.Add(panel.Status);
        panel.Root.Children.Add(panel.Rows);
        panel.Root.Visibility = visible ? Visibility.Visible : Visibility.Collapsed;
        Content.Children.Add(panel.Root);
    }

    internal void Start()
    {
        if (canvases is not null) _ = canvases.RefreshAsync();
        if (Route == Route.Workspace) new WorkspacePage(Content, connection, lifetime.Token, () => !disposed && Matches(context, Route), context?.Profile.Endpoint).Start();
        foreach (var (operation, panel) in panels)
            if (panel.Root.Visibility == Visibility.Visible) _ = LoadAsync(operation);
    }

    internal void Update()
    {
        if (!Matches(context, Route) || context is null) return;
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
            panels[ManagementOperation.Run].Root.Visibility = Visibility.Visible;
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
        panels[op].Root.Visibility = Visibility.Visible;
        if (Route == Route.Library)
        {
            panels[ManagementOperation.Preview].Rows.Children.Clear();
            panels[ManagementOperation.Preview].Root.Visibility = Visibility.Collapsed;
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
        if (disposed || !Matches(context, Route) || panel.Root.Visibility != Visibility.Visible) return;
        if (panel.Pending) { if (operation != ManagementOperation.Run) panel.Dirty = true; return; }
        var id = operation is ManagementOperation.History or ManagementOperation.Run or
            ManagementOperation.Artifact or ManagementOperation.Preview ? selected : null;
        var grant = Management.Availability(connection, operation);
        panel.Refresh.IsEnabled = grant == ManagementAvailability.Available;
        if (grant != ManagementAvailability.Available || connection is null)
        {
            panel.Rows.Children.Clear();
            panel.Status.Text = grant == ManagementAvailability.Denied ? "Permission denied." :
                connection is null ? "Connect to a daemon to continue." : "Unavailable on this daemon build.";
            return;
        }
        panel.Pending = true;
        panel.Refresh.IsEnabled = false;
        panel.Status.Text = "Loading…";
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
                panels[ManagementOperation.Preview].Root.Visibility = result.Previewable ? Visibility.Visible : Visibility.Collapsed;
                if (result.Previewable) await LoadAsync(ManagementOperation.Preview);
            }
        }
        catch (OperationCanceledException) when (disposed) { }
        catch (GatewayException error)
        {
            if (disposed || !Matches(context, Route) || (id is not null && id != selected)) return;
            panel.Rows.Children.Clear();
            panel.Status.Text = operation == ManagementOperation.Run && Management.ErrorText(error) != "The daemon denied access."
                ? "Run not confirmed. Check history before trying again." : Management.ErrorText(error);
        }
        finally
        {
            panel.Pending = false;
            if (!disposed && Matches(context, Route))
            {
                panel.Refresh.IsEnabled = true;
                UpdateRun();
                if (panel.Dirty) { panel.Dirty = false; _ = LoadAsync(operation); }
                if (operation == ManagementOperation.Run) _ = LoadAsync(ManagementOperation.History);
            }
        }
    }

    private void RenderRows(ManagementOperation operation, Panel panel, ManagementResult result)
    {
        panel.Rows.Children.Clear();
        panel.Status.Text = result.Fields.Count == 0 ? "No results." : "";
        foreach (var row in result.Fields)
        {
            if (operation == ManagementOperation.Preview && result.Html)
            {
                var id = selected;
                panel.Rows.Children.Add(CanvasContent.StaticHtml(row.Text, () => !disposed && Matches(context, Route) && id == selected));
            }
            else panel.Rows.Children.Add(Text($"{row.Id}: {row.Text}"));
            if (operation is ManagementOperation.Jobs or ManagementOperation.Artifacts)
            {
                var verb = operation == ManagementOperation.Jobs ? "History" : "Open";
                var button = new Button { Content = verb };
                AutomationProperties.SetName(button, $"{verb}: {row.Id}");
                button.Click += async (_, _) => await SelectAsync(row.Id);
                panel.Rows.Children.Add(button);
            }
        }
        if (operation == ManagementOperation.Jobs && selected is not null && !result.Fields.Any(row => row.Id == selected))
        {
            selected = null;
            panels[ManagementOperation.History].Root.Visibility = Visibility.Collapsed;
            panels[ManagementOperation.Run].Root.Visibility = Visibility.Collapsed;
        }
    }

    public void Dispose()
    {
        disposed = true;
        memory?.Reset();
        memorySync?.Dispose();
        confirmation?.Hide();
        lifetime.Cancel();
        lifetime.Dispose();
    }
}
