using System.Globalization;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Media;
using Microsoft.UI.Xaml.Shapes;
using static Metiq.App.Gateway.DesktopContract.Method;

namespace Metiq.App;

internal sealed partial class MemoryPage
{
    private readonly StackPanel graphRows = new() { Spacing = 8 };
    private readonly StackPanel graphEvidence = new() { Spacing = 8 };
    private readonly ComboBox graphType = Filter("Link type", MemoryGraph.Types);
    private readonly ComboBox graphScope = Filter("Graph scope", MemoryBrowser.Scopes);
    private readonly TextBox graphTag = new() { Header = "Graph tag" };
    private MemoryGraph graph = new();
    private Dictionary<string, object>? graphQuery;
    private MemoryGraph.Edge? evidenceEdge;
    private string? evidenceCursor;
    private long graphRevision;
    private bool graphPending;
    private ContentDialog? linkConfirmation;

    private void AddGraph()
    {
        if (!Allows(Method_memory_graph_get)) return;
        Content.Children.Add(Text("Memory graph"));
        Content.Children.Add(graphType);
        Content.Children.Add(graphScope);
        Content.Children.Add(graphTag);
        Content.Children.Add(Action("Show graph", () => QueryGraph(null)));
        Content.Children.Add(graphRows);
        Content.Children.Add(graphEvidence);
    }

    private Task QueryGraph(MemoryGraph.Ref? root)
    {
        Dictionary<string, object> query = new() { ["limit"] = 30 };
        if (root is not null) query["root"] = root.Parameters;
        foreach (var (key, value) in new[] { ("scopes", FilterValue(graphScope)), ("tags", graphTag.Text.Trim()), ("linkTypes", FilterValue(graphType)) })
            if (value.Length != 0) query[key] = new[] { value };
        return Run(token => ReadGraph(query, null, token));
    }

    private void ClearEvidence()
    {
        linkConfirmation?.Hide();
        evidenceEdge = null; evidenceCursor = null; graphEvidence.Children.Clear();
    }

    private void ClearGraph()
    {
        graph = new(); graphRows.Children.Clear(); ClearEvidence();
    }

    private void InvalidateGraph()
    {
        if (graphQuery is null || viewing is null) return;
        graphRevision++;
        graphPending = true;
        ClearGraph();
        RefreshGraph();
    }

    private void RefreshGraph()
    {
        if (busy || !graphPending || graphQuery is not { } query || viewing is null || !current()) return;
        graphPending = false;
        _ = Run(token => ReadGraph(query, null, token));
    }

    private async Task ReadGraph(Dictionary<string, object> query, string? cursor, CancellationToken token)
    {
        graphQuery = query;
        if (cursor is null) ClearGraph();
        var revision = graphRevision;
        Dictionary<string, object> request = new(query);
        if (cursor is not null) request["cursor"] = cursor;
        JsonElement reply;
        try { reply = await Call(Method_memory_graph_get, request, token); }
        catch (GatewayException e) when (cursor is not null && MemoryBrowser.Stale(e))
        {
            await ReadGraph(query, null, token);
            return;
        }
        if (revision != graphRevision) return;
        graph.Append(reply);
        RenderGraph();
    }

    private void RenderGraph()
    {
        graphRows.Children.Clear();
        if (graph.Nodes.Count == 0) graphRows.Children.Add(Text("No records in this graph."));
        else
        {
            var canvas = new Canvas();
            AutomationProperties.SetAccessibilityView(canvas, Microsoft.UI.Xaml.Automation.Peers.AccessibilityView.Raw);
            var nodes = graph.Nodes.Values.ToArray();
            var edges = graph.VisibleEdges.ToArray();
            canvas.Height = ((nodes.Length + 4) / 5) * 42;
            void Draw(double width)
            {
                canvas.Children.Clear();
                var points = nodes.Select((node, i) => (node.Key, X: width * (i % 5 + 0.5) / 5, Y: 21 + i / 5 * 42))
                    .ToDictionary(point => point.Key);
                var brush = Text("").Foreground;
                foreach (var edge in edges)
                {
                    var a = points[edge.Source]; var b = points[edge.Target];
                    canvas.Children.Add(new Line { X1 = a.X, Y1 = a.Y, X2 = b.X, Y2 = b.Y, Stroke = brush, StrokeThickness = 1, Opacity = 0.5 });
                }
                for (int i = 0; i < nodes.Length; i++)
                {
                    var point = points[nodes[i].Key];
                    var number = new TextBlock { Text = (i + 1).ToString(), HorizontalAlignment = HorizontalAlignment.Center,
                        VerticalAlignment = VerticalAlignment.Center, FontSize = 11 };
                    var marker = new Border { Child = number, Background = (Brush)Application.Current.Resources["SolidBackgroundFillColorBaseBrush"],
                        BorderBrush = brush, BorderThickness = new Thickness(1), CornerRadius = new CornerRadius(14), Width = 28, Height = 28 };
                    Canvas.SetLeft(marker, point.X - 14); Canvas.SetTop(marker, point.Y - 14);
                    canvas.Children.Add(marker);
                }
            }
            canvas.SizeChanged += (_, e) => Draw(e.NewSize.Width);
            graphRows.Children.Add(canvas);
            for (int i = 0; i < nodes.Length; i++)
            {
                var node = nodes[i];
                graphRows.Children.Add(Text($"{i + 1}. {node.Name}"));
                if (node.Record is { } record && Allows(Method_memory_get))
                    graphRows.Children.Add(Action($"Open {node.Name}", () => Open(record)));
                graphRows.Children.Add(Action($"Focus graph on {node.Name}", () => QueryGraph(node.Key)));
            }
            foreach (var edge in edges)
                graphRows.Children.Add(Action($"{graph.Nodes[edge.Source].Name} → {edge.Type} → {graph.Nodes[edge.Target].Name}",
                    () => Run(token => InspectEdge(edge, token))));
            if (Allows(Method_memory_link_put)) AddLinkControls(nodes.Where(n => n.Record is not null).ToArray());
        }
        if (graph.Truncated) graphRows.Children.Add(Text("Graph is truncated. Narrow the filters or focus a record."));
        if (graph.Cursor is { } cursor && graphQuery is { } query)
            graphRows.Children.Add(Action("More graph results", () => Run(token => ReadGraph(query, cursor, token))));
    }

    private void AddLinkControls(MemoryGraph.Node[] records)
    {
        if (records.Length < 2) return;
        var src = new ComboBox { Header = "Source record", ItemsSource = records, DisplayMemberPath = "Name" };
        var dst = new ComboBox { Header = "Target record", ItemsSource = records, DisplayMemberPath = "Name" };
        var kind = new ComboBox { Header = "New link type", ItemsSource = MemoryGraph.WritableTypes, SelectedIndex = 0 };
        graphRows.Children.Add(src); graphRows.Children.Add(dst); graphRows.Children.Add(kind);
        graphRows.Children.Add(Action("Add link", () => Run(token =>
        {
            if (src.SelectedItem is not MemoryGraph.Node a || dst.SelectedItem is not MemoryGraph.Node b || a.Key == b.Key ||
                kind.SelectedItem is not string type)
            {
                notice.Text = "Select two different records and a link type.";
                return Task.CompletedTask;
            }
            return WriteLink(Method_memory_link_put, new() { ["sourceId"] = a.Key.Id, ["targetId"] = b.Key.Id, ["type"] = type }, token);
        })));
    }

    private async Task InspectEdge(MemoryGraph.Edge edge, CancellationToken token)
    {
        ClearEvidence(); evidenceEdge = edge;
        graphEvidence.Children.Add(Text("Link evidence and actions"));
        if (edge.Editable && Allows(Method_memory_link_put))
        {
            var confidence = new TextBox { Header = "Link confidence (0–1)", Text = edge.Confidence?.ToString(CultureInfo.CurrentCulture) ?? "" };
            graphEvidence.Children.Add(confidence);
            graphEvidence.Children.Add(Action("Save confidence", () => Run(ct =>
            {
                if (!double.TryParse(confidence.Text, out var value) || !(value >= 0 && value <= 1))
                {
                    notice.Text = "Enter a confidence between 0 and 1.";
                    return Task.CompletedTask;
                }
                var request = edge.Mutation(); request["confidence"] = value;
                return WriteLink(Method_memory_link_put, request, ct);
            })));
        }
        if (edge.Editable && Allows(Method_memory_link_remove))
            graphEvidence.Children.Add(Action("Remove link…", () => ConfirmRemoveLink(edge)));
        if (Allows(Method_memory_graph_link_evidence))
        {
            var rows = new StackPanel { Spacing = 8 };
            graphEvidence.Children.Add(rows);
            await ReadEvidence(edge, rows, null, token);
        }
    }

    private async Task ReadEvidence(MemoryGraph.Edge edge, StackPanel rows, string? cursor, CancellationToken token)
    {
        if (cursor is null) { rows.Children.Clear(); evidenceCursor = null; }
        var revision = graphRevision;
        Dictionary<string, object> request = new() { ["linkId"] = edge.Id, ["limit"] = 30 };
        if (cursor is not null) request["cursor"] = cursor;
        JsonElement reply;
        try { reply = await Call(Method_memory_graph_link_evidence, request, token); }
        catch (GatewayException error) when (cursor is not null && MemoryBrowser.Stale(error))
        {
            await ReadEvidence(edge, rows, null, token);
            return;
        }
        if (revision != graphRevision) return;
        if (rows.Children.LastOrDefault() is Button) rows.Children.RemoveAt(rows.Children.Count - 1);
        foreach (var item in MemoryBrowser.Rows(reply, "items"))
            rows.Children.Add(Text($"{item.String("role")}: {item.String("version_id")}"));
        if (rows.Children.Count == 0) rows.Children.Add(Text("No admitted evidence."));
        evidenceCursor = reply.String("nextCursor");
        if (evidenceCursor is { } nextPage) rows.Children.Add(Action("More evidence", () => Run(ct => ReadEvidence(edge, rows, nextPage, ct))));
    }

    private async Task ConfirmRemoveLink(MemoryGraph.Edge edge)
    {
        if (linkConfirmation is not null || busy || Content.XamlRoot is null || evidenceEdge != edge || !current()) return;
        linkConfirmation = new ContentDialog
        {
            XamlRoot = Content.XamlRoot, Title = "Remove this link?", PrimaryButtonText = "Remove link",
            CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close
        };
        ContentDialogResult result;
        try { result = await linkConfirmation.ShowAsync(); }
        finally { linkConfirmation = null; }
        if (result == ContentDialogResult.Primary && evidenceEdge == edge)
            await Run(token => WriteLink(Method_memory_link_remove, edge.Mutation(), token));
    }

    private async Task WriteLink(string method, Dictionary<string, object> request, CancellationToken token)
    {
        if (graphQuery is not { } query) return;
        try { await MemoryGraph.Write(connection, method, request, token); }
        catch (GatewayException) { ClearGraph(); graphPending = true; throw; }
        await ReadGraph(query, null, token);
    }
}
