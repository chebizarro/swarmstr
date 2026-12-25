using System.Text.Json;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class WorkspacePage(StackPanel root, IOperatorConnection? connection,
                                    CancellationToken cancel, Func<bool> current)
{
    private readonly TextBlock status = Label("");
    private readonly StackPanel rows = new() { Spacing = 4 };
    private readonly StackPanel review = new() { Spacing = 4 };
    private int revision;

    internal void Start()
    {
        root.Children.Add(Label("Terminal is unavailable on Windows. No native control has qualified."));
        var refresh = new Button { Content = "Refresh managed worktrees" };
        refresh.Click += async (_, _) => await LoadAsync();
        root.Children.Add(refresh);
        root.Children.Add(status);
        root.Children.Add(rows);
        root.Children.Add(review);
        _ = LoadAsync();
    }

    private static TextBlock Label(string text) => new() { Text = text,
        TextWrapping = Microsoft.UI.Xaml.TextWrapping.Wrap, IsTextSelectionEnabled = true };

    private static JsonElement Field(JsonElement item, string name) =>
        item.TryObjectProperty(name, out var value) ? value : default;

    private static IEnumerable<JsonElement> Items(JsonElement payload, string field) =>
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
            var payload = await WorkspaceReview.ListAsync(connection, cancel);
            if (!current() || request != revision) return;
            foreach (var tree in Items(payload, "worktrees"))
            {
                if (tree.Text("id") is not { Length: > 0 } id) continue;
                var button = new Button { Content = $"{tree.Text("name") ?? id} · {tree.Text("branch")} · {tree.Text("baseRef")}" };
                button.Click += async (_, _) => await SelectAsync(id);
                rows.Children.Add(button);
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
        try
        {
            var tree = await WorkspaceReview.StatusAsync(connection, id, cancel);
            if (!current() || request != revision) return;
            review.Children.Add(Label($"{tree.Text("branch")} · ahead {Field(tree, "ahead")} · behind {Field(tree, "behind")}"));
            foreach (var file in Items(tree, "files"))
                review.Children.Add(Label($"{file.Text("index")}{file.Text("worktree")}  {file.Text("path")}"));
            await DiffAsync(id, null, request);
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error) { if (current() && request == revision) status.Text = Management.ErrorText(error); }
    }

    private async Task DiffAsync(string id, string? cursor, int request)
    {
        try
        {
            var diff = await WorkspaceReview.DiffAsync(connection, id, cursor, cancel);
            if (!current() || request != revision) return;
            foreach (var file in Items(diff, "files"))
            {
                var patch = Label(file.Text("patch") ?? "");
                patch.FontFamily = new Microsoft.UI.Xaml.Media.FontFamily("Consolas");
                string suffix = Field(file, "binary").ValueKind == JsonValueKind.True ? " (binary)" :
                    Field(file, "truncated").ValueKind == JsonValueKind.True ? " (truncated)" : "";
                review.Children.Add(new Expander { Header = file.Text("path") + suffix, Content = patch });
            }
            status.Text = "";
            if (diff.Text("cursor") is { Length: > 0 } next && next != cursor)
            {
                var more = new Button { Content = "Load more diff files" };
                more.Click += async (_, _) => { review.Children.Remove(more); await DiffAsync(id, next, request); };
                review.Children.Add(more);
            }
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error) { if (current() && request == revision) status.Text = Management.ErrorText(error); }
    }
}
