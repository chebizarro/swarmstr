using System.Text.Json;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Documents;
using Microsoft.UI.Xaml.Media;

namespace Metiq.App;

internal sealed class CanvasLibrary(IOperatorConnection? owner, CancellationToken cancel, Func<bool> current)
{
    internal const string Read = "canvas-read";
    private readonly StackPanel list = new() { Spacing = 4 };
    private readonly StackPanel document = new() { Spacing = 4 };
    private string? selected;
    private int revision;

    internal void Attach(StackPanel root)
    {
        root.Children.Add(WorkspacePage.Label("Canvases"));
        var refresh = new Button { Content = "Refresh canvases" };
        refresh.Click += async (_, _) => await RefreshAsync();
        root.Children.Add(refresh);
        root.Children.Add(list);
        root.Children.Add(document);
    }

    internal async Task RefreshAsync()
    {
        int request = ++revision;
        if (!current()) return;
        try
        {
            if (owner is null) throw new GatewayException("closed");
            var rows = await TasksContract.Call(owner, Read, "canvas.list", new { }, cancel);
            if (!current() || request != revision) return;
            list.Children.Clear();
            document.Children.Clear();
            var ids = WorkspacePage.Items(rows, "canvases").Select(row => row.Text("id"))
                .OfType<string>().Where(id => id.Length != 0).Distinct(StringComparer.Ordinal).ToArray();
            if (ids.Length == 0) list.Children.Add(WorkspacePage.Label("No canvases found."));
            foreach (var id in ids)
            {
                var button = new Button { Content = id };
                button.Click += (_, _) => Open(id);
                list.Children.Add(button);
            }
            if (selected is { } existing && ids.Contains(existing)) Open(existing);
            else selected = null;
        }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (GatewayException)
        {
            if (!current() || request != revision) return;
            list.Children.Clear(); document.Children.Clear();
            list.Children.Add(WorkspacePage.Label("Canvases are unavailable."));
        }
    }

    private void Open(string id)
    {
        selected = id;
        document.Children.Clear();
        if (owner is not null) document.Children.Add(CanvasContent.Document(owner, id, cancel, () => current() && selected == id));
    }
}

internal static class CanvasContent
{
    internal static StackPanel Document(IOperatorConnection owner, string id, CancellationToken cancel, Func<bool> current)
    {
        var pane = new StackPanel();
        pane.Children.Add(WorkspacePage.Label("Loading canvas…"));
        int lifetime = 0;
        pane.Unloaded += (_, _) => lifetime++;
        pane.Loaded += async (_, _) =>
        {
            int request = ++lifetime;
            bool Active() => request == lifetime && current() && !cancel.IsCancellationRequested;
            try
            {
                var reply = await TasksContract.Call(owner, CanvasLibrary.Read, "canvas.get", new { id }, cancel);
                if (!Active()) return;
                var canvas = reply.At("canvas");
                if (canvas.Text("id") != id || canvas.Text("data") is not { } source) throw new GatewayException("protocol");
                pane.Children.Clear();
                switch (canvas.Text("content_type"))
                {
                    case "html": pane.Children.Add(StaticHtml(source, Active)); break;
                    case "markdown":
                        var markdown = new RichTextBlock { IsTextSelectionEnabled = true };
                        foreach (var line in source.Split('\n'))
                        {
                            var stripped = line.TrimStart('#');
                            bool heading = line.Length - stripped.Length is >= 1 and <= 6 && stripped.StartsWith(' ');
                            var paragraph = new Paragraph();
                            var run = new Run { Text = heading ? stripped[1..] : line };
                            if (heading)
                            {
                                var bold = new Bold();
                                bold.Inlines.Add(run);
                                paragraph.Inlines.Add(bold);
                            }
                            else paragraph.Inlines.Add(run);
                            markdown.Blocks.Add(paragraph);
                        }
                        pane.Children.Add(markdown);
                        break;
                    case "json":
                        var json = WorkspacePage.Label(PrettyJson(source));
                        json.FontFamily = new FontFamily("Consolas");
                        pane.Children.Add(json);
                        break;
                    default: pane.Children.Add(WorkspacePage.Label("Unsupported canvas format.")); break;
                }
            }
            catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
            catch (GatewayException) { if (Active()) { pane.Children.Clear(); pane.Children.Add(WorkspacePage.Label("Canvas is unavailable.")); } }
        };
        return pane;
    }

    private static string PrettyJson(string source)
    {
        try { using var doc = JsonDocument.Parse(source); return JsonSerializer.Serialize(doc.RootElement, new JsonSerializerOptions { WriteIndented = true }); }
        catch (JsonException) { return source; }
    }

    internal static ContentControl BoardHtml(JsonElement widget, string endpoint, IOperatorConnection owner,
        CancellationToken cancel, Func<bool> current)
    {
        const string feature = "board-frame";
        var ticket = widget.Text("viewTicket");
        var path = widget.Text("frameUrl");
        Uri? frame = null;
        if (!string.IsNullOrEmpty(ticket) && path is not null && path.StartsWith("/__metiq__/board/", StringComparison.Ordinal) &&
            Uri.TryCreate(endpoint, UriKind.Absolute, out var gateway) && gateway.UserInfo.Length == 0 &&
            gateway.Scheme is "ws" or "wss" or "http" or "https")
        {
            var origin = new UriBuilder(gateway.Scheme is "wss" or "https" ? "https" : "http", gateway.Host, gateway.Port).Uri;
            if (Uri.TryCreate(origin, path, out var url) && url.GetLeftPart(UriPartial.Authority) == origin.GetLeftPart(UriPartial.Authority) &&
                url.Query == "?bt=" + Uri.EscapeDataString(ticket)) frame = url;
        }
        var declaredOrigins = widget.At("declared").At("netOrigins");
        var origins = widget.Text("grantState") == "granted" && declaredOrigins.ValueKind == JsonValueKind.Array ?
            declaredOrigins.EnumerateArray().Where(origin => origin.ValueKind == JsonValueKind.String)
            .Select(origin => Uri.TryCreate(origin.GetString(), UriKind.Absolute, out var uri) ? uri : null).OfType<Uri>().ToArray() : [];
        return Host(() => frame is null ? Task.FromResult<WebComponentHost?>(null) : WebComponentHost.MakeBoardAsync(frame, origins,
            name => current() && name == feature, async request =>
            {
                if (!current()) return null;
                var method = request.Verb switch
                {
                    WebComponentBridge.Verb.AuthorizePrompt => "board.prompt.authorize",
                    WebComponentBridge.Verb.ReadBinding => "board.data.read",
                    WebComponentBridge.Verb.Action => "board.action",
                    WebComponentBridge.Verb.Event => "board.event",
                    _ => null,
                };
                if (method is null || !TasksContract.Allows(owner, feature, method)) return null;
                var args = request.Params.EnumerateObject().ToDictionary(field => field.Name, field => field.Value);
                args["ticket"] = JsonSerializer.SerializeToElement(ticket);
                try
                {
                    var result = await TasksContract.Call(owner, feature, method, args, cancel);
                    return current() ? JsonSerializer.SerializeToElement(new { source = "metiq-board-host", type = "response", id = request.Id, ok = true, result }) : null;
                }
                catch (GatewayException)
                {
                    return current() ? JsonSerializer.SerializeToElement(new { source = "metiq-board-host", type = "response", id = request.Id, ok = false, error = "Request failed" }) : null;
                }
            }), current, "HTML widget");
    }

    internal static ContentControl StaticHtml(string html, Func<bool> current) =>
        Host(() => WebComponentHost.MakeStaticAsync(html), current, "HTML preview");

    internal static ContentControl Host(Func<Task<WebComponentHost?>> create, Func<bool> current, string title)
    {
        var pane = new ContentControl();
        AutomationProperties.SetName(pane, title);
        int epoch = 0;
        WebComponentHost? host = null;
        pane.Loaded += async (_, _) =>
        {
            int request = ++epoch;
            if (!current()) return;
            pane.Content = WorkspacePage.Label($"Loading {title.ToLowerInvariant()}…");
            WebComponentHost? next;
            try { next = await create(); }
            catch (Exception error) when (HostFailure(error)) { next = null; }
            if (epoch != request || !current()) { await CloseHost(next); return; }
            host = next;
            if (host is null) { pane.Content = WorkspacePage.Label($"{title} is unavailable."); return; }
            host.View.MinHeight = 240;
            pane.Content = host.View;
        };
        pane.Unloaded += async (_, _) =>
        {
            epoch++;
            var previous = host;
            host = null;
            pane.Content = null;
            await CloseHost(previous);
        };
        return pane;
    }

    private static bool HostFailure(Exception error) => error is IOException or UnauthorizedAccessException or
        TimeoutException or InvalidOperationException or System.Runtime.InteropServices.COMException;

    private static async Task CloseHost(WebComponentHost? host)
    {
        if (host is null) return;
        try { await host.DisposeAsync(); }
        catch (Exception error) when (HostFailure(error))
        {
            // A failed cleanup is diagnostic, not a reason to crash the native shell.
            System.Diagnostics.Trace.TraceError("Could not remove the isolated HTML profile: {0}", error.GetType().Name);
        }
    }
}
