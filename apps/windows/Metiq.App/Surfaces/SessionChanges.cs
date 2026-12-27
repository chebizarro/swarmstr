using System.Text.Json;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Media;

namespace Metiq.App;

internal sealed class SessionChanges(StackPanel root, IOperatorConnection connection, string session,
                                     CancellationToken cancel, Func<bool> current)
{
    private readonly StackPanel rows = new() { Spacing = 4 };
    private readonly TextBlock status = WorkspacePage.Label("");
    private readonly TextBlock preview = WorkspacePage.Label("");
    private readonly ContentControl htmlPreview = new();
    private int revision;

    internal void Start()
    {
        root.Children.Clear();
        root.Children.Add(WorkspacePage.Label("Files touched by this session"));
        root.Children.Add(WorkspacePage.Label("This list is not a Git diff."));
        var refresh = new Button { Content = "Refresh touched files" };
        refresh.Click += async (_, _) => await LoadAsync();
        root.Children.Add(refresh);
        root.Children.Add(status);
        root.Children.Add(rows);
        preview.FontFamily = new FontFamily("Consolas");
        root.Children.Add(preview);
        root.Children.Add(htmlPreview);
        _ = LoadAsync();
    }

    private async Task LoadAsync()
    {
        int request = ++revision;
        rows.Children.Clear(); preview.Text = ""; htmlPreview.Content = null; status.Text = "Loading touched files…";
        try
        {
            var result = await WorkspaceReview.ReadAsync(connection, ReviewRead.SessionFiles, new { sessionKey = session }, cancel);
            if (!current() || request != revision) return;
            if (result.Text("sessionKey") != session) throw new GatewayException("protocol");
            foreach (var file in WorkspacePage.Items(result, "files"))
            {
                if (file.Text("path") is not { Length: > 0 } path) continue;
                if (WorkspacePage.Field(file, "missing").ValueKind == JsonValueKind.True)
                    rows.Children.Add(WorkspacePage.Label($"{path} (Unavailable)"));
                else
                {
                    var open = new Button { Content = path };
                    open.Click += async (_, _) => await PreviewAsync(path);
                    rows.Children.Add(open);
                }
            }
            status.Text = rows.Children.Count == 0 ? "No touched files reported." : "";
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error) { if (current() && request == revision) status.Text = Management.ErrorText(error); }
    }

    private async Task PreviewAsync(string path)
    {
        int request = ++revision;
        preview.Text = ""; htmlPreview.Content = null; status.Text = "Loading file…";
        try
        {
            var result = await WorkspaceReview.ReadAsync(connection, ReviewRead.SessionFile, new { sessionKey = session, path }, cancel);
            if (!current() || request != revision) return;
            var file = WorkspacePage.Field(result, "file");
            if (result.Text("sessionKey") != session || file.Text("path") != path) throw new GatewayException("protocol");
            status.Text = path;
            var text = file.Text("content") ?? "";
            if (Path.GetExtension(path).ToLowerInvariant() is not (".html" or ".htm")) { preview.Text = text; return; }
            const string feature = "session-files";
            var reply = await TasksContract.Call(connection, feature, "sessions.files.preview", new { sessionKey = session, path, html = text }, cancel);
            if (reply.Text("status") != "ready" || reply.Text("previewId") is not { Length: > 0 } previewId || reply.Text("html") is not { } html)
                throw new GatewayException("protocol");
            await TasksContract.Call(connection, feature, "sessions.files.preview.release", new { sessionKey = session, path, previewId }, CancellationToken.None);
            if (current() && request == revision) htmlPreview.Content = CanvasContent.StaticHtml(html, () => current() && request == revision);
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException error) { if (current() && request == revision) status.Text = Management.ErrorText(error); }
    }
}
