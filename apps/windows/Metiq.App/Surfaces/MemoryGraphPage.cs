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
    private readonly StackPanel graphSelection = new() { Spacing = 8 };
    private readonly Canvas diagram = new();
    private readonly ScrollViewer graphViewport = new()
    {
        ZoomMode = ZoomMode.Enabled, MinZoomFactor = 0.75f, MaxZoomFactor = 2.5f,
        HorizontalScrollMode = ScrollMode.Enabled, HorizontalScrollBarVisibility = ScrollBarVisibility.Auto,
        VerticalScrollMode = ScrollMode.Enabled, VerticalScrollBarVisibility = ScrollBarVisibility.Auto
    };
    private readonly TextBlock graphEmpty = Text("Choose filters, then select Show graph.");
    private readonly StackPanel legend = new() { Orientation = Orientation.Horizontal, Spacing = 12 };
    private readonly Dictionary<MemoryGraph.Ref, Button> graphMarkers = [];
    private readonly List<(MemoryGraph.Edge Edge, Line Line)> graphLines = [];
    private readonly ListView graphNodes = new() { SelectionMode = ListViewSelectionMode.Single, MaxHeight = 220 };
    private readonly ListView graphRelations = new() { SelectionMode = ListViewSelectionMode.Single, MaxHeight = 220 };
    private readonly ComboBox graphType = Filter("Link type", MemoryGraph.Types);
    private readonly ComboBox graphScope = Filter("Graph scope", MemoryBrowser.Scopes);
    private readonly TextBox graphTag = new() { Header = "Graph tag" };
    private MemoryGraph graph = new();
    private Dictionary<string, object>? graphQuery;
    private MemoryGraph.Edge? evidenceEdge;
    private string? evidenceCursor;
    private long graphRevision;
    private bool graphPending, restoringGraphSelection;
    private ContentDialog? linkConfirmation;

    private void AddGraph()
    {
        if (!Allows(Method_memory_graph_get)) return;
        var canvas = new Grid { RowSpacing = 8 };
        canvas.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        canvas.RowDefinitions.Add(new RowDefinition { Height = new GridLength(1, GridUnitType.Star) });
        canvas.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        var tools = new CommandBar { DefaultLabelPosition = CommandBarDefaultLabelPosition.Right, IsOpen = false };
        void Command(string title, Symbol icon, Func<Task> click)
        {
            var button = new AppBarButton { Label = title, Icon = new SymbolIcon(icon) };
            button.Click += async (_, _) => await click();
            tools.PrimaryCommands.Add(button);
        }
        Task Zoom(float step)
        {
            graphViewport.ChangeView(null, null, step == 0 ? 1 : Math.Clamp(graphViewport.ZoomFactor + step, .75f, 2.5f));
            return Task.CompletedTask;
        }
        Command("Show graph", Symbol.Refresh, () => QueryGraph(null));
        Command("Zoom out", Symbol.ZoomOut, () => Zoom(-.25f));
        Command("Reset zoom", Symbol.Zoom, () => Zoom(0));
        Command("Zoom in", Symbol.ZoomIn, () => Zoom(.25f));
        canvas.Children.Add(tools);
        graphViewport.Content = diagram;
        graphViewport.SizeChanged += (_, e) => SizeGraph(e.NewSize.Width, e.NewSize.Height);
        Grid.SetRow(graphViewport, 1); canvas.Children.Add(graphViewport);
        graphEmpty.VerticalAlignment = VerticalAlignment.Center;
        graphEmpty.HorizontalAlignment = HorizontalAlignment.Center;
        Grid.SetRow(graphEmpty, 1); canvas.Children.Add(graphEmpty);
        var key = new ScrollViewer { Content = legend, HorizontalScrollMode = ScrollMode.Enabled, HorizontalScrollBarVisibility = ScrollBarVisibility.Auto };
        AutomationProperties.SetName(key, "Link type legend");
        Grid.SetRow(key, 2); canvas.Children.Add(key);
        var inspector = new StackPanel { Spacing = 10 };
        var filters = new StackPanel { Spacing = 6 };
        filters.Children.Add(graphType); filters.Children.Add(graphScope); filters.Children.Add(graphTag);
        inspector.Children.Add(new Expander { Header = "Graph filters", Content = filters });
        inspector.Children.Add(graphSelection); inspector.Children.Add(graphEvidence);
        AutomationProperties.SetName(graphNodes, "Graph nodes");
        AutomationProperties.SetName(graphRelations, "Graph relations");
        graphNodes.SelectionChanged += (_, e) =>
        {
            if (restoringGraphSelection || graphNodes.SelectedItem is not ListViewItem { Tag: MemoryGraph.Node node }) return;
            if (busy) { RestoreGraphSelection(graphNodes, e); return; }
            SelectGraphNode(node);
        };
        graphRelations.SelectionChanged += async (_, e) =>
        {
            if (restoringGraphSelection || graphRelations.SelectedItem is not ListViewItem { Tag: MemoryGraph.Edge edge }) return;
            if (busy) { RestoreGraphSelection(graphRelations, e); return; }
            graphNodes.SelectedItem = null;
            graphSelection.Children.Clear();
            await Run(token => InspectEdge(edge, token));
        };
        inspector.Children.Add(Heading("Nodes")); inspector.Children.Add(graphNodes);
        inspector.Children.Add(Heading("Relations")); inspector.Children.Add(graphRelations);
        inspector.Children.Add(graphRows);
        views.Items.Add(new PivotItem { Header = "Graph", Content = TwoPane(canvas, Scroll(inspector), 2) });
        ClearGraph();
    }

    private void RestoreGraphSelection(ListView view, SelectionChangedEventArgs e)
    {
        restoringGraphSelection = true;
        view.SelectedItem = e.RemovedItems.FirstOrDefault();
        restoringGraphSelection = false;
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
        graphSelection.Children.Clear(); graphNodes.Items.Clear(); graphRelations.Items.Clear();
        diagram.Children.Clear(); graphMarkers.Clear(); graphLines.Clear(); legend.Children.Clear();
        graphEmpty.Text = "Choose filters, then select Show graph.";
        graphEmpty.Visibility = Visibility.Visible;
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

    private static Line LinkLine(string type, Brush brush)
    {
        double[][] patterns = [[], [7, 4], [2, 3], [10, 3, 2, 3], [4, 3], [13, 5], [1, 4], [8, 2, 2, 2], [5, 2, 1, 2]];
        var dash = new DoubleCollection();
        foreach (var length in patterns[Math.Max(0, Array.IndexOf(MemoryGraph.Types, type))]) dash.Add(length);
        return new Line { Stroke = brush, StrokeThickness = 1.5, StrokeDashArray = dash, IsHitTestVisible = false };
    }

    private void SizeGraph(double width, double height)
    {
        const int columns = 3;
        diagram.Width = Math.Max(510, width);
        diagram.Height = Math.Max(height, ((graphMarkers.Count + columns - 1) / columns) * 94);
        var points = graphMarkers.Keys.Select((key, i) => (key, X: diagram.Width * (i % columns + .5) / columns, Y: 47 + i / columns * 94))
            .ToDictionary(point => point.key);
        foreach (var (edge, line) in graphLines)
        {
            var a = points[edge.Source]; var b = points[edge.Target];
            line.X1 = a.X; line.Y1 = a.Y; line.X2 = b.X; line.Y2 = b.Y;
        }
        foreach (var (key, marker) in graphMarkers)
        {
            Canvas.SetLeft(marker, points[key].X - 74); Canvas.SetTop(marker, points[key].Y - 22);
        }
    }

    private void SelectGraphNode(MemoryGraph.Node node)
    {
        graphRelations.SelectedItem = null;
        ClearEvidence(); ShowGraphSelection(node.Key);
        graphSelection.Children.Clear();
        graphSelection.Children.Add(Text(node.Name));
        if (node.Record is { } record && Allows(Method_memory_get))
            graphSelection.Children.Add(Action("Open record", () => Open(record)));
        graphSelection.Children.Add(Action("Focus graph here", () => QueryGraph(node.Key)));
    }

    private void ShowGraphSelection(MemoryGraph.Ref? selected = null)
    {
        foreach (var (key, marker) in graphMarkers) marker.BorderThickness = new Thickness(key == selected ? 3 : 1);
        foreach (var (edge, line) in graphLines) line.StrokeThickness = evidenceEdge?.Id == edge.Id ? 3 : 1.5;
    }

    private void RenderGraph()
    {
        var selected = (graphNodes.SelectedItem as ListViewItem)?.Tag as MemoryGraph.Node;
        graphRows.Children.Clear(); graphNodes.Items.Clear(); graphRelations.Items.Clear();
        diagram.Children.Clear(); graphMarkers.Clear(); graphLines.Clear(); legend.Children.Clear();
        graphEmpty.Text = "No records in this graph.";
        graphEmpty.Visibility = graph.Nodes.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        var foreground = Text("").Foreground;
        foreach (var edge in graph.VisibleEdges)
        {
            var line = LinkLine(edge.Type, foreground);
            diagram.Children.Add(line); graphLines.Add((edge, line));
            var title = $"{graph.Nodes[edge.Source].Name} → {edge.Type} → {graph.Nodes[edge.Target].Name}";
            var row = new ListViewItem { Content = Text(title), Tag = edge };
            AutomationProperties.SetName(row, title);
            graphRelations.Items.Add(row);
        }
        foreach (var type in graphLines.Select(x => x.Edge.Type).Distinct().Order())
        {
            var sample = LinkLine(type, foreground);
            sample.Width = 32; sample.Height = 14; sample.X2 = 32; sample.Y1 = sample.Y2 = 7;
            var entry = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 4 };
            entry.Children.Add(sample); entry.Children.Add(Text(type)); legend.Children.Add(entry);
        }
        foreach (var node in graph.Nodes.Values)
        {
            var row = new ListViewItem { Content = Text(node.Name), Tag = node };
            AutomationProperties.SetName(row, node.Name);
            graphNodes.Items.Add(row);
            var title = Text(node.Name); title.MaxLines = 2; title.TextTrimming = TextTrimming.CharacterEllipsis;
            var marker = new Button
            {
                Width = 148, Height = 44, Content = title, BorderBrush = foreground,
                Background = (Brush)Application.Current.Resources["SolidBackgroundFillColorBaseBrush"]
            };
            AutomationProperties.SetName(marker, $"Select node {node.Name}");
            marker.Click += (_, _) => graphNodes.SelectedItem = row;
            diagram.Children.Add(marker); graphMarkers.Add(node.Key, marker);
            if (selected?.Key == node.Key)
            {
                restoringGraphSelection = true;
                graphNodes.SelectedItem = row;
                restoringGraphSelection = false;
            }
        }
        ShowGraphSelection(selected?.Key);
        SizeGraph(graphViewport.ActualWidth, graphViewport.ActualHeight);
        if (Allows(Method_memory_link_put)) AddLinkControls(graph.Nodes.Values.Where(n => n.Record is not null).ToArray());
        if (graph.Truncated) graphRows.Children.Add(Message(Text("Graph is truncated. Narrow the filters or focus a record."), InfoBarSeverity.Warning));
        if (graph.Cursor is { } cursor && graphQuery is { } query)
            graphRows.Children.Add(Action("More graph results", () => Run(token => ReadGraph(query, cursor, token))));
    }

    private void AddLinkControls(MemoryGraph.Node[] records)
    {
        if (records.Length < 2) return;
        var src = new ComboBox { Header = "Source record", ItemsSource = records, DisplayMemberPath = "Name" };
        var dst = new ComboBox { Header = "Target record", ItemsSource = records, DisplayMemberPath = "Name" };
        var kind = new ComboBox { Header = "New link type", ItemsSource = MemoryGraph.WritableTypes, SelectedIndex = 0 };
        var fields = new StackPanel { Spacing = 12 };
        fields.Children.Add(src); fields.Children.Add(dst); fields.Children.Add(kind);
        graphRows.Children.Add(new Expander { Header = "Add a link", Content = fields });
        fields.Children.Add(Action("Add link", () => Run(token =>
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
        ShowGraphSelection();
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
