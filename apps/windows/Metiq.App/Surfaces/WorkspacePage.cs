using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Documents;
using Microsoft.UI.Xaml.Media;

namespace Metiq.App;

internal sealed class WorkspacePage(StackPanel root, IOperatorConnection? connection,
                                    CancellationToken cancel, Func<bool> current, string? endpoint)
{
    private readonly TextBlock status = Label("");
    private readonly TextBlock receipt = Label("");
    private readonly StackPanel rows = new() { Spacing = 4 };
    private readonly StackPanel review = new() { Spacing = 4 };
    private readonly TextBox restore = new() { Header = "Removed worktree ID" };
    private int revision;
    private bool busy;

    internal void Start()
    {
        var terminalNotice = ShellStyle.Status();
        ShellStyle.Show(terminalNotice, "Terminal is unavailable on Windows. No native control has qualified.");
        root.Children.Add(terminalNotice);
        var worktrees = new StackPanel { Spacing = 12, Children = { ShellStyle.Heading("Managed worktrees"), status, rows } };
        root.Children.Add(ShellStyle.Card(worktrees));
        root.Children.Add(review);
        if (WorkspaceReview.CanManage(connection)) AddAdmin();
        if (CanRefresh) _ = LoadAsync();
        else status.Text = "Worktree listing is unavailable for this connection.";
    }

    internal bool CanRefresh => WorkspaceReview.Allows(connection, ReviewRead.List);
    internal Task RefreshAsync() => LoadAsync();

    private void AddAdmin()
    {
        var repo = new TextBox { Header = "Repository path on daemon" };
        var name = new TextBox { Header = "Name (optional)" };
        var baseRef = new TextBox { Header = "Base ref (optional)" };
        var create = new Button { Content = "Create…", IsEnabled = false };
        repo.TextChanged += (_, _) => create.IsEnabled = !string.IsNullOrWhiteSpace(repo.Text);
        create.Click += async (_, _) =>
        {
            var args = new { repoRoot = repo.Text.Trim(), name = name.Text.Trim(), baseRef = baseRef.Text.Trim() };
            if (args.repoRoot.Length > 0) await MutateAsync(WorktreeAction.Create, args, "Create worktree?",
                $"Repository: {args.repoRoot}\nName: {(args.name.Length == 0 ? "Automatic" : args.name)}\nBase: {(args.baseRef.Length == 0 ? "HEAD" : args.baseRef)}", "Create");
        };
        var restoreButton = new Button { Content = "Restore…", IsEnabled = false };
        restore.TextChanged += (_, _) => restoreButton.IsEnabled = !string.IsNullOrWhiteSpace(restore.Text);
        restoreButton.Click += async (_, _) =>
        {
            var id = restore.Text.Trim();
            if (id.Length > 0) await MutateAsync(WorktreeAction.Restore, new { id }, "Restore worktree?", id, "Restore");
        };
        var gc = new Button { Content = "Garbage collect…" };
        gc.Click += async (_, _) => await MutateAsync(WorktreeAction.GarbageCollect, new { }, "Garbage collect worktrees?",
            "Removed entries will no longer be available for restore.", "Garbage collect");
        var admin = new StackPanel { Spacing = 12, Children = { repo, name, baseRef, create, restore, restoreButton, gc, receipt } };
        root.Children.Add(ShellStyle.Section("Worktree administration", admin));
    }

    private async Task MutateAsync(WorktreeAction action, object args, string title, string description, string confirm, string? removedId = null)
    {
        if (busy || !current() || !WorkspaceReview.CanManage(connection) || root.XamlRoot is not { } xamlRoot) return;
        busy = true;
        try
        {
            var dialog = new ContentDialog { XamlRoot = xamlRoot, Title = title,
                Content = Label($"{endpoint}\n{description}"), PrimaryButtonText = confirm, CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close };
            if (await dialog.ShowAsync() != ContentDialogResult.Primary || !current()) return;
            receipt.Text = "Waiting for the daemon…";
            var result = await WorkspaceReview.ManageAsync(connection, action, args, true, cancel);
            if (!current()) return;
            switch (action)
            {
                case WorktreeAction.Remove:
                    if (Field(result, "removed").ValueKind != JsonValueKind.True || removedId is null) throw new GatewayException("protocol");
                    restore.Text = removedId;
                    receipt.Text = $"Removed {removedId}. " + (result.Text("snapshotError") is { } error ? $"Snapshot failed: {error}" :
                        result.Text("snapshotRef") is { } snapshot ? $"Snapshot: {snapshot}" : "No snapshot returned.");
                    break;
                case WorktreeAction.GarbageCollect:
                    var removed = Items(result, "removed").ToArray();
                    receipt.Text = $"Garbage collection removed {removed.Length} entries.";
                    if (removed.Any(item => item.ValueKind == JsonValueKind.String && item.GetString() == restore.Text)) restore.Text = "";
                    break;
                default:
                    var id = result.Text("id") ?? throw new GatewayException("protocol");
                    receipt.Text = action == WorktreeAction.Create ? $"Created {id}." : $"Restored {id}.";
                    break;
            }
            await LoadAsync();
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error) { if (current()) receipt.Text = error.IsPermissionDenial || error.Code == "denied" ? Management.ErrorText(error) : "Operation not confirmed. Refresh the worktree list before trying again."; }
        finally { busy = false; }
    }

    internal static TextBlock Label(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };

    internal static JsonElement Field(JsonElement item, string name) =>
        item.TryObjectProperty(name, out var value) ? value : default;

    internal static IEnumerable<JsonElement> Items(JsonElement payload, string field) =>
        payload.TryObjectProperty(field, out var array) && array.ValueKind == JsonValueKind.Array
            ? array.EnumerateArray() : throw new GatewayException("protocol");

    private async Task LoadAsync()
    {
        int request = ++revision;
        rows.Children.Clear();
        review.Children.Clear();
        status.Text = "Loading worktrees…";
        try
        {
            var payload = await WorkspaceReview.ReadAsync(connection, ReviewRead.List, new { }, cancel);
            if (!current() || request != revision) return;
            foreach (var tree in Items(payload, "worktrees"))
            {
                if (tree.Text("id") is not { Length: > 0 } id) continue;
                string title = $"{tree.Text("name") ?? id} · {tree.Text("branch")} · Base: {tree.Text("baseRef")}";
                var row = new StackPanel { Spacing = 8 };
                if (WorkspaceReview.Allows(connection, ReviewRead.Status))
                {
                    var button = new Button { Content = new TextBlock { Text = title, TextWrapping = TextWrapping.Wrap } };
                    Microsoft.UI.Xaml.Automation.AutomationProperties.SetName(button, title);
                    button.Click += async (_, _) => await SelectAsync(id);
                    row.Children.Add(button);
                }
                else row.Children.Add(Label(title));
                if (WorkspaceReview.CanManage(connection))
                {
                    var remove = new Button { Content = "Remove…" };
                    remove.Click += async (_, _) => await MutateAsync(WorktreeAction.Remove, new { id }, "Remove worktree?",
                        $"{title}\n{id}\nUncommitted changes may prevent removal.", "Remove", id);
                    row.Children.Add(remove);
                }
                rows.Children.Add(row);
            }
            status.Text = rows.Children.Count == 0 ? "No managed worktrees." : "";
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error) { if (current() && request == revision) status.Text = Management.ErrorText(error); }
    }

    private async Task SelectAsync(string id)
    {
        int request = ++revision;
        review.Children.Clear();
        status.Text = "Loading review…";
        var statusRows = new StackPanel { Spacing = 6 };
        review.Children.Add(statusRows);
        review.Children.Add(Label("Unified diff"));
        await Task.WhenAll(StatusAsync(statusRows, id, null, request), DiffAsync(id, null, request));
    }

    private async Task StatusAsync(StackPanel statusRows, string id, string? cursor, int request)
    {
        try
        {
            var tree = await WorkspaceReview.ReadAsync(connection, ReviewRead.Status, cursor is null ? new { id } : (object)new { id, cursor }, cancel);
            if (!current() || request != revision) return;
            var next = tree.Text("cursor");
            if ((next is not null) != (Field(tree, "truncated").ValueKind == JsonValueKind.True) ||
                next is not null && (next.Length == 0 || next == cursor)) throw new GatewayException("protocol");
            var files = Items(tree, "files").ToArray();
            if (cursor is null)
            {
                statusRows.Children.Add(Label($"{tree.Text("branch")} · Ahead {Field(tree, "ahead")} · Behind {Field(tree, "behind")}"));
                if (files.Length == 0 && next is null) statusRows.Children.Add(Label("No uncommitted changes."));
            }
            foreach (var file in files) statusRows.Children.Add(Label($"{file.Text("index")}{file.Text("worktree")}  {file.Text("path")}"));
            if (next is not null) More(statusRows, "Load more status files", () => StatusAsync(statusRows, id, next, request));
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error)
        {
            if (!current() || request != revision) return;
            if (WorkspaceReview.Allows(connection, ReviewRead.Status))
            {
                var message = Label(Management.ErrorText(error));
                statusRows.Children.Add(message);
                More(statusRows, "Retry status page", () => { statusRows.Children.Remove(message); return StatusAsync(statusRows, id, cursor, request); });
            }
            else statusRows.Children.Add(Label(Management.ErrorText(error)));
        }
    }

    private static RichTextBlock Highlight(string patch)
    {
        var block = new RichTextBlock { FontFamily = new FontFamily("Consolas"), IsTextSelectionEnabled = true };
        var paragraph = new Paragraph();
        block.Blocks.Add(paragraph);
        foreach (var line in patch.Split('\n'))
        {
            if (paragraph.Inlines.Count != 0) paragraph.Inlines.Add(new LineBreak());
            var run = new Run { Text = line };
            if (line.StartsWith("@@", StringComparison.Ordinal) || line.StartsWith("+++ ", StringComparison.Ordinal) || line.StartsWith("--- ", StringComparison.Ordinal))
                run.FontWeight = Microsoft.UI.Text.FontWeights.Bold;
            else if (line.StartsWith('+')) run.TextDecorations = Windows.UI.Text.TextDecorations.Underline;
            else if (line.StartsWith('-')) run.FontStyle = Windows.UI.Text.FontStyle.Italic;
            paragraph.Inlines.Add(run);
        }
        return block;
    }

    private static void More(StackPanel parent, string title, Func<Task> load)
    {
        var more = new Button { Content = title };
        more.Click += async (_, _) => { parent.Children.Remove(more); await load(); };
        parent.Children.Add(more);
    }

    private async Task DiffAsync(string id, string? cursor, int request)
    {
        try
        {
            var diff = await WorkspaceReview.ReadAsync(connection, ReviewRead.Diff, cursor is null ? new { id } : (object)new { id, cursor }, cancel);
            if (!current() || request != revision) return;
            var next = diff.Text("cursor");
            if (next is not null && next == cursor) throw new GatewayException("protocol");
            var files = Items(diff, "files").ToArray();
            if (cursor is null && files.Length == 0) review.Children.Add(Label("No diff files."));
            foreach (var file in files)
            {
                string suffix = Field(file, "binary").ValueKind == JsonValueKind.True ? " (Binary; patch omitted)" :
                    Field(file, "truncated").ValueKind == JsonValueKind.True ? " (Truncated)" : "";
                review.Children.Add(new Expander { Header = file.Text("path") + suffix, Content = Highlight(file.Text("patch") ?? "") });
            }
            status.Text = "";
            if (!string.IsNullOrEmpty(next)) More(review, "Load more diff files", () => DiffAsync(id, next, request));
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error)
        {
            if (!current() || request != revision) return;
            status.Text = Management.ErrorText(error);
            if (WorkspaceReview.Allows(connection, ReviewRead.Diff)) More(review, "Retry diff page", () => DiffAsync(id, cursor, request));
        }
    }
}
