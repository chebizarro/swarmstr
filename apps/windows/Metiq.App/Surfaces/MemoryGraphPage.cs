using System.Diagnostics;
using System.Globalization;
using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Markup;
using Microsoft.UI.Xaml.Media;
using Microsoft.UI.Xaml.Shapes;
using GatewayClient = Metiq.Gateway;
using PathShape = Microsoft.UI.Xaml.Shapes.Path;
using static Metiq.App.Gateway.DesktopContract.Method;

namespace Metiq.App;

internal sealed partial class MemoryPage
{
    private readonly StackPanel graphRows = new() { Spacing = 8 };
    private readonly StackPanel graphEvidence = new() { Spacing = 8 };
    private readonly StackPanel graphSelection = new() { Spacing = 8 };
    private readonly Grid diagram = new() { Width = MemoryGraphView.Width, HorizontalAlignment = HorizontalAlignment.Left };
    private readonly ItemsRepeater graphLabels = new();
    private readonly PathShape graphPath = new() { IsHitTestVisible = false, StrokeThickness = 1.5 };
    private readonly Line selectedLine = new() { IsHitTestVisible = false, StrokeThickness = 3, Visibility = Visibility.Collapsed };
    private readonly Border selectedMarker = new() { Width = 154, Height = 50, BorderThickness = new Thickness(3), Visibility = Visibility.Collapsed };
    private readonly TextBlock graphSummary = Text("");
    private readonly InfoBar graphWarning = Message(Text("Graph is truncated. Narrow the filters or focus a record."), InfoBarSeverity.Warning);
    private readonly Button graphMore = new() { Content = "More graph results", Visibility = Visibility.Collapsed };
    private readonly ComboBox graphSource = new() { Header = "Source record", DisplayMemberPath = "Name" };
    private readonly ComboBox graphTarget = new() { Header = "Target record", DisplayMemberPath = "Name" };
    private Expander? graphLinkEditor;
    private MemoryGraphView? graphView;
    private readonly ScrollViewer graphViewport = new()
    {
        ZoomMode = ZoomMode.Enabled, MinZoomFactor = 0.75f, MaxZoomFactor = 2.5f,
        HorizontalScrollMode = ScrollMode.Enabled, HorizontalScrollBarVisibility = ScrollBarVisibility.Auto,
        VerticalScrollMode = ScrollMode.Enabled, VerticalScrollBarVisibility = ScrollBarVisibility.Auto
    };
    private readonly TextBlock graphEmpty = Text("Choose filters, then select Show graph.");
    private readonly StackPanel legend = new() { Orientation = Orientation.Horizontal, Spacing = 12 };
    private readonly ListView graphNodes = new() { SelectionMode = ListViewSelectionMode.Single, MaxHeight = 220 };
    private readonly ListView graphRelations = new() { SelectionMode = ListViewSelectionMode.Single, MaxHeight = 220 };
    private readonly ComboBox graphType = Filter("Link type", MemoryGraph.Types);
    private readonly ComboBox graphScope = Filter("Graph scope", MemoryBrowser.Scopes);
    private readonly TextBox graphTag = new() { Header = "Graph tag" };
    private MemoryGraph graph = new();
    private Dictionary<string, object>? graphQuery, requestedGraph;
    private MemoryGraph.Edge? evidenceEdge;
    private string? evidenceCursor;
    private long graphRevision, requestedGraphAt;
    private PivotItem? graphTab;
    private EventHandler<RenderedEventArgs>? graphFrameProbe;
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
        SetupGraphDiagram();
        graphViewport.Content = diagram;
        AutomationProperties.SetName(graphViewport, "Graph diagram");
        Grid.SetRow(graphViewport, 1); canvas.Children.Add(graphViewport);
        graphEmpty.VerticalAlignment = VerticalAlignment.Center;
        graphEmpty.HorizontalAlignment = HorizontalAlignment.Center;
        Grid.SetRow(graphEmpty, 1); canvas.Children.Add(graphEmpty);
        var key = new ScrollViewer { Content = legend, HorizontalScrollMode = ScrollMode.Enabled, HorizontalScrollBarVisibility = ScrollBarVisibility.Auto };
        AutomationProperties.SetName(key, "Link type legend");
        Grid.SetRow(key, 2); canvas.Children.Add(key);
        var inspector = new StackPanel { Spacing = 10 };
        var filters = new StackPanel { Spacing = 6 };
        AutomationProperties.SetName(graphType, "Link type");
        AutomationProperties.SetName(graphScope, "Graph scope");
        AutomationProperties.SetName(graphTag, "Graph tag");
        AutomationProperties.SetLiveSetting(graphSummary, AutomationLiveSetting.Polite);
        inspector.Children.Add(graphSummary);
        filters.Children.Add(graphType); filters.Children.Add(graphScope); filters.Children.Add(graphTag);
        inspector.Children.Add(new Expander { Header = "Graph filters", Content = filters });
        inspector.Children.Add(graphSelection); inspector.Children.Add(graphEvidence);
        SetupGraphList(graphNodes, "Graph nodes", item => (item as MemoryGraph.Node)?.Name);
        SetupGraphList(graphRelations, "Graph relations", item => (item as MemoryGraphView.Relation)?.Name);
        graphNodes.SelectionChanged += (_, e) =>
        {
            if (restoringGraphSelection || graphNodes.SelectedItem is not MemoryGraph.Node node) return;
            if (busy) { RestoreGraphSelection(graphNodes, e); return; }
            SelectGraphNode(node);
        };
        graphRelations.SelectionChanged += async (_, e) =>
        {
            if (restoringGraphSelection || graphRelations.SelectedItem is not MemoryGraphView.Relation relation) return;
            if (busy) { RestoreGraphSelection(graphRelations, e); return; }
            graphNodes.SelectedItem = null;
            graphSelection.Children.Clear();
            await Run(token => InspectEdge(relation.Edge, token));
        };
        inspector.Children.Add(Heading("Nodes")); inspector.Children.Add(graphNodes);
        inspector.Children.Add(Heading("Relations")); inspector.Children.Add(graphRelations);
        if (Allows(Method_memory_link_put)) AddLinkControls();
        graphWarning.IsOpen = false;
        graphMore.Click += async (_, _) =>
        {
            if (graph.Cursor is { } cursor && graphQuery is { } query)
                await Run(token => ReadGraph(query, cursor, token));
        };
        graphRows.Children.Add(graphWarning);
        graphRows.Children.Add(graphMore);
        inspector.Children.Add(graphRows);
        var scroll = Scroll(inspector, "Graph inspector");
        graphTab = new PivotItem { Header = "Graph", Content = TwoPane(canvas, scroll, 2) };
        views.Items.Add(graphTab);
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
        // Keep the latest filter when the recently opened Records pane is
        // still loading. Don't silently discard a Show graph action.
        requestedGraph = query;
        requestedGraphAt = GatewayClient.GraphTraceEnabled ? Stopwatch.GetTimestamp() : 0;
        graphRevision++;
        RefreshGraph();
        return Task.CompletedTask;
    }

    private void ClearEvidence()
    {
        linkConfirmation?.Hide();
        evidenceEdge = null; evidenceCursor = null; graphEvidence.Children.Clear();
    }

    private void ClearGraph()
    {
        StopGraphFrameProbe();
        graph = new(); graphView = null; ClearEvidence();
        graphSelection.Children.Clear();
        graphNodes.ItemsSource = graphRelations.ItemsSource = graphLabels.ItemsSource = null;
        graphSource.ItemsSource = graphTarget.ItemsSource = null;
        graphPath.Data = null; diagram.MinHeight = 0; legend.Children.Clear();
        graphWarning.IsOpen = false;
        graphMore.Visibility = Visibility.Collapsed;
        if (graphLinkEditor is not null) graphLinkEditor.Visibility = Visibility.Collapsed;
        ShowGraphSelection();
        graphSummary.Text = "";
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
        if (busy || viewing is null || !current()) return;
        var query = requestedGraph ?? (graphPending ? graphQuery : null);
        if (query is null) return;
        graphPending = false;
        var requestedAt = requestedGraph is not null ? requestedGraphAt : 0;
        requestedGraph = null;
        _ = Run(token => ReadGraph(query, null, token, requestedAt));
    }

    private async Task ReadGraph(Dictionary<string, object> query, string? cursor, CancellationToken token, long requestedAt = 0)
    {
        var startedAt = requestedAt != 0 ? Stopwatch.GetTimestamp() : 0;
        graphQuery = query;
        if (cursor is null)
        {
            ClearEvidence(); graphSelection.Children.Clear();
            graphMore.Visibility = Visibility.Collapsed;
            graphSummary.Text = "Loading graph…";
        }
        var revision = graphRevision;
        var previous = cursor is null ? new MemoryGraph() : graph;
        Dictionary<string, object> request = new(query);
        if (cursor is not null) request["cursor"] = cursor;
        try
        {
            var reply = await Call(Method_memory_graph_get, request, token);
            var replyAt = requestedAt != 0 ? Stopwatch.GetTimestamp() : 0;
            if (revision != graphRevision || !current()) return;
            var (updated, view) = await Task.Run(() =>
            {
                var next = previous.WithPage(reply);
                return (next, new MemoryGraphView(next, token));
            }, token);
            token.ThrowIfCancellationRequested();
            if (revision != graphRevision || !current()) return;
            graph = updated;
            RenderGraph(view, cursor is not null);
            if (requestedAt != 0) TraceGraphFrame(view, revision, requestedAt, startedAt, replyAt);
        }
        catch (GatewayException e) when (cursor is not null && revision == graphRevision && current() && MemoryBrowser.Stale(e))
        {
            await ReadGraph(query, null, token);
        }
        catch (GatewayException)
        {
            if (revision == graphRevision && cursor is null && current()) ClearGraph();
            throw;
        }
        catch (Exception e) when (e is System.Runtime.InteropServices.COMException or ArgumentException or InvalidCastException)
        {
            if (GatewayClient.GraphTraceEnabled) GatewayClient.TraceGraph($"memory_graph_visual_error type={e.GetType().Name} hresult={e.HResult:X8}");
            if (revision == graphRevision && current()) ClearGraph();
            throw new GatewayException("protocol");
        }
        catch (Exception e) when (GatewayClient.GraphTraceEnabled && e is not OperationCanceledException)
        {
            GatewayClient.TraceGraph($"memory_graph_unexpected_error type={e.GetType().Name} hresult={e.HResult:X8}");
            throw;
        }
    }

    private void TraceGraphFrame(MemoryGraphView view, long revision, long requestedAt, long startedAt, long replyAt)
    {
        var publishedAt = Stopwatch.GetTimestamp();
        StopGraphFrameProbe();
        graphFrameProbe = (_, _) =>
        {
            StopGraphFrameProbe();
            if (graphRevision != revision || !current() || !ReferenceEquals(views.SelectedItem, graphTab) ||
                !graphViewport.IsLoaded || graphViewport.ActualWidth <= 0 || graphViewport.ActualHeight <= 0) return;
            var frameAt = Stopwatch.GetTimestamp();
            GatewayClient.TraceGraph(FormattableString.Invariant($"memory_graph_ui nodes={view.Nodes.Length} relations={view.Relations.Length} queue_ms={Stopwatch.GetElapsedTime(requestedAt, startedAt).TotalMilliseconds:F3} rpc_ms={Stopwatch.GetElapsedTime(startedAt, replyAt).TotalMilliseconds:F3} project_publish_ms={Stopwatch.GetElapsedTime(replyAt, publishedAt).TotalMilliseconds:F3} frame_ms={Stopwatch.GetElapsedTime(requestedAt, frameAt).TotalMilliseconds:F3}"));
        };
        CompositionTarget.Rendered += graphFrameProbe;
    }

    private void StopGraphFrameProbe()
    {
        if (graphFrameProbe is not { } handler) return;
        CompositionTarget.Rendered -= handler;
        graphFrameProbe = null;
    }

    private static void SetupGraphList(ListView list, string name, Func<object, string?> label)
    {
        AutomationProperties.SetName(list, name);
        list.ItemTemplate = (DataTemplate)XamlReader.Load("""
            <DataTemplate xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation">
                <TextBlock Text="{Binding Name}" TextWrapping="Wrap" />
            </DataTemplate>
            """);
        list.ContainerContentChanging += (_, e) => AutomationProperties.SetName(e.ItemContainer,
            e.InRecycleQueue || e.Item is null ? "" : label(e.Item) ?? "");
    }

    private void SetupGraphDiagram()
    {
        var brush = Text("").Foreground;
        graphPath.Stroke = selectedLine.Stroke = selectedMarker.BorderBrush = brush;
        graphLabels.Layout = new UniformGridLayout
        {
            MinItemWidth = MemoryGraphView.CellWidth, MinItemHeight = MemoryGraphView.CellHeight,
            MaximumRowsOrColumns = MemoryGraphView.Columns, Orientation = Orientation.Horizontal
        };
        graphLabels.IsHitTestVisible = false;
        graphLabels.ItemTemplate = (DataTemplate)XamlReader.Load("""
            <DataTemplate xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation">
                <Grid>
                    <Border Width="148" Height="44" BorderThickness="1" HorizontalAlignment="Center" VerticalAlignment="Center"
                            BorderBrush="{ThemeResource TextFillColorPrimaryBrush}" Background="{ThemeResource SolidBackgroundFillColorBaseBrush}">
                        <TextBlock Text="{Binding Name}" Margin="6,0" VerticalAlignment="Center" TextWrapping="Wrap"
                                   MaxLines="2" TextTrimming="CharacterEllipsis" />
                    </Border>
                </Grid>
            </DataTemplate>
            """);
        // The labels are presentation only. Keyboard and Narrator use the named,
        // virtualized node and relation lists, rather than hundreds of canvas peers.
        AutomationProperties.SetAccessibilityView(graphLabels, AccessibilityView.Raw);
        diagram.Children.Add(graphPath);
        diagram.Children.Add(selectedLine);
        diagram.Children.Add(graphLabels);
        var highlight = new Canvas { IsHitTestVisible = false };
        highlight.Children.Add(selectedMarker);
        diagram.Children.Add(highlight);
        diagram.Background = new SolidColorBrush(Microsoft.UI.Colors.Transparent);
        diagram.Tapped += (_, e) =>
        {
            if (busy || graphView is not { } view) return;
            var point = e.GetPosition(diagram);
            if (point.X < 0 || point.X >= MemoryGraphView.Width || point.Y < 0) return;
            int column = (int)(point.X / MemoryGraphView.CellWidth), row = (int)(point.Y / MemoryGraphView.CellHeight);
            int index = row * MemoryGraphView.Columns + column;
            if (index >= view.Nodes.Length) return;
            var center = MemoryGraphView.Center(index);
            if (Math.Abs(point.X - center.X) <= 74 && Math.Abs(point.Y - center.Y) <= 22)
            {
                graphNodes.SelectedItem = view.Nodes[index];
                graphNodes.ScrollIntoView(view.Nodes[index]);
            }
        };
    }

    private static DoubleCollection LinkDashes(string type)
    {
        var dash = new DoubleCollection();
        foreach (var length in MemoryGraphView.Pattern(type)) dash.Add(length);
        return dash;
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
        selectedMarker.Visibility = selectedLine.Visibility = Visibility.Collapsed;
        if (graphView is not { } view) return;
        if (selected is not null && Array.FindIndex(view.Nodes, node => node.Key == selected) is var index && index >= 0)
        {
            var center = MemoryGraphView.Center(index);
            Canvas.SetLeft(selectedMarker, center.X - 77);
            Canvas.SetTop(selectedMarker, center.Y - 25);
            selectedMarker.Visibility = Visibility.Visible;
        }
        if (evidenceEdge is not { } edge || !graph.Nodes.ContainsKey(edge.Source) || !graph.Nodes.ContainsKey(edge.Target)) return;
        var segment = view.Locate(edge);
        selectedLine.X1 = segment.Start.X; selectedLine.Y1 = segment.Start.Y;
        selectedLine.X2 = segment.End.X; selectedLine.Y2 = segment.End.Y;
        selectedLine.StrokeDashArray = LinkDashes(edge.Type);
        selectedLine.Visibility = Visibility.Visible;
    }

    private void RenderGraph(MemoryGraphView view, bool append)
    {
        var prior = graphView;
        if (prior is null || !prior.DrawingSegments.AsSpan().SequenceEqual(view.DrawingSegments))
            graphPath.Data = CreateGraphGeometry(view.DrawingSegments);
        var selected = append ? (graphNodes.SelectedItem as MemoryGraph.Node)?.Key : null;
        var relation = append ? (graphRelations.SelectedItem as MemoryGraphView.Relation)?.Edge.Id : null;
        graphView = view;
        restoringGraphSelection = true;
        try
        {
            if (prior is null || !prior.Nodes.SequenceEqual(view.Nodes))
                graphNodes.ItemsSource = graphLabels.ItemsSource = view.Nodes;
            if (prior is null || !prior.Relations.SequenceEqual(view.Relations))
                graphRelations.ItemsSource = view.Relations;
            graphNodes.SelectedItem = selected is null ? null : view.Nodes.FirstOrDefault(node => node.Key == selected);
            graphRelations.SelectedItem = relation is null ? null : view.Relations.FirstOrDefault(row => row.Edge.Id == relation);
        }
        finally { restoringGraphSelection = false; }
        graphEmpty.Text = "No records in this graph.";
        graphEmpty.Visibility = view.Nodes.Length == 0 ? Visibility.Visible : Visibility.Collapsed;
        diagram.MinHeight = view.Height;
        if (prior is null || !prior.LinkTypes.SequenceEqual(view.LinkTypes))
        {
            legend.Children.Clear();
            foreach (var type in view.LinkTypes)
            {
                var sample = new Line { Stroke = graphPath.Stroke, StrokeThickness = 1.5, StrokeDashArray = LinkDashes(type),
                    Width = 32, Height = 14, X2 = 32, Y1 = 7, Y2 = 7, IsHitTestVisible = false };
                var entry = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 4 };
                entry.Children.Add(sample); entry.Children.Add(Text(type)); legend.Children.Add(entry);
            }
        }
        ShowGraphSelection(selected);
        if (graphLinkEditor is not null)
        {
            if (prior is null || !prior.Records.SequenceEqual(view.Records))
                graphSource.ItemsSource = graphTarget.ItemsSource = view.Records;
            graphLinkEditor.Visibility = view.Records.Length >= 2 ? Visibility.Visible : Visibility.Collapsed;
        }
        graphWarning.IsOpen = graph.Truncated;
        graphMore.Visibility = graph.Cursor is null ? Visibility.Collapsed : Visibility.Visible;
        graphSummary.Text = $"Graph: {view.Nodes.Length} nodes, {view.Relations.Length} relations.";
    }

    private static Geometry? CreateGraphGeometry(MemoryGraphView.Segment[] segments)
    {
        if (segments.Length == 0) return null;
        // Layout and dash segmentation ran off-thread. Publish one aggregate
        // native geometry, not a separate visual or UIA provider per segment.
        var geometry = new PathGeometry();
        foreach (var segment in segments)
        {
            var figure = new PathFigure { StartPoint = new Windows.Foundation.Point(segment.Start.X, segment.Start.Y), IsFilled = false };
            figure.Segments.Add(new LineSegment { Point = new Windows.Foundation.Point(segment.End.X, segment.End.Y) });
            geometry.Figures.Add(figure);
        }
        return geometry;
    }

    private void AddLinkControls()
    {
        var kind = new ComboBox { Header = "New link type", ItemsSource = MemoryGraph.WritableTypes, SelectedIndex = 0 };
        var fields = new StackPanel { Spacing = 12 };
        fields.Children.Add(graphSource); fields.Children.Add(graphTarget); fields.Children.Add(kind);
        graphLinkEditor = new Expander { Header = "Add a link", Content = fields, Visibility = Visibility.Collapsed };
        graphRows.Children.Add(graphLinkEditor);
        fields.Children.Add(Action("Add link", () => Run(token =>
        {
            if (graphSource.SelectedItem is not MemoryGraph.Node a || graphTarget.SelectedItem is not MemoryGraph.Node b || a.Key == b.Key ||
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
