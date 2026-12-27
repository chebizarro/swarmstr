using System.Diagnostics;
using System.Globalization;
using System.Text.Json;
using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class MemoryGraphTests
{
    private static object Ref(string id) => new { kind = "lineage", id };
    private static object Node(string id) => new { kind = "lineage", id, record = new
        { id = "version-" + id, lineageId = id, reference = new { id = "version-" + id } } };
    private static object Edge(string target, string revision = "r1") => new
        { id = "link", revision, type = "related_to", source = Ref("a"), target = Ref(target) };
    private static JsonElement Page(object[] nodes, object[] edges, string? nextCursor = null) =>
        JsonSerializer.SerializeToElement(new { nodes, edges, nextCursor, truncated = false });

    [Fact]
    public void MemoryGraphHidesEdgeToInvisibleRecord()
    {
        var graph = new MemoryGraph();
        graph.Append(Page([Node("a"), Ref("hidden")], [Edge("hidden")]));
        Assert.Single(graph.Nodes);
        Assert.Empty(graph.VisibleEdges);
    }

    [Fact]
    public void MemoryGraphPagesLargeNeighbourhood()
    {
        var graph = new MemoryGraph();
        graph.Append(Page([Node("a"), .. Enumerable.Range(1, 29).Select(i => Node(i.ToString()))], [], "snapshot"));
        Assert.Equal("snapshot", graph.Cursor);
        graph.Append(Page([Ref("a"), Node("b")], [Edge("b")]));
        Assert.Equal(31, graph.Nodes.Count);
        Assert.Single(graph.VisibleEdges);
        Assert.Null(graph.Cursor);
    }

    [Fact]
    public void ProjectionKeepsOnlyAdmittedRowsAndPreservesPreviousPage()
    {
        var before = new MemoryGraph().WithPage(Page([Node("a"), Node("b")], [Edge("b")], "page-two"));
        var appended = before.WithPage(Page([Node("c")], []));
        var filtered = new MemoryGraph().WithPage(Page([Node("a")], [Edge("b")]));
        var beforeView = new MemoryGraphView(before, CancellationToken.None);
        var view = new MemoryGraphView(filtered, CancellationToken.None);
        Assert.Equal("page-two", before.Cursor);
        Assert.Equal(2, beforeView.Nodes.Length);
        Assert.Equal(3, appended.Nodes.Count);
        Assert.Single(beforeView.Relations);
        Assert.Single(view.Nodes);
        Assert.Empty(view.Relations);
        Assert.Empty(view.DrawingSegments);
        Assert.NotEmpty(beforeView.DrawingSegments);
        var endpoints = beforeView.Locate(beforeView.Relations[0].Edge);
        Assert.Equal(endpoints.Start, beforeView.DrawingSegments[0].Start);
        Assert.Equal(endpoints.End, beforeView.DrawingSegments[^1].End);
    }

    [Fact]
    public void ViewModelProjectsFiveThousandRecordsWithinBudget()
    {
        const int size = 5000;
        var ids = Enumerable.Range(0, size).Select(i => i.ToString(CultureInfo.InvariantCulture)).ToArray();
        var edges = Enumerable.Range(1, size - 1).Select(i => (object)new
        {
            id = "link-" + ids[i], revision = "r1", type = "supports", source = Ref(ids[i - 1]), target = Ref(ids[i])
        }).ToArray();
        var page = Page(ids.Select(Node).ToArray(), edges);
        static MemoryGraphView Project(JsonElement payload) =>
            new(new MemoryGraph().WithPage(payload), CancellationToken.None);
        _ = Project(page); // Exclude first-use JIT and serializer metadata from steady-state projection.
        var samples = new double[3];
        for (int i = 0; i < samples.Length; i++)
        {
            var start = Stopwatch.GetTimestamp();
            var view = Project(page);
            samples[i] = Stopwatch.GetElapsedTime(start).TotalMilliseconds;
            Assert.Equal(size, view.Nodes.Length);
            Assert.Equal(size - 1, view.Relations.Length);
            Assert.True(view.DrawingSegments.Length >= view.Relations.Length);
        }
        // A runnable projection must meet the budget even when other tests
        // occasionally preempt this worker during one or two rounds.
        var best = samples.Min();
        Assert.True(best < 300, $"5,000-record projection best of 3 was {best:F1} ms (rounds: {string.Join(", ", samples.Select(ms => ms.ToString("F1", CultureInfo.InvariantCulture)))}) and did not meet the <300 ms budget");
    }

    [Fact]
    public async Task MemoryLinkRequiresAdmin()
    {
        var peer = new Peer(false);
        foreach (var method in new[] { "memory.link.put", "memory.link.remove" })
            await Assert.ThrowsAsync<GatewayException>(() => MemoryGraph.Write(peer, method, [], CancellationToken.None));
        Assert.Empty(peer.Writes);
    }

    [Fact]
    public async Task MemoryLinkEditSupersedesNotRewrites()
    {
        var peer = new Peer(true);
        var before = new MemoryGraph();
        before.Append(Page([Node("a"), Node("b")], [Edge("b")]));
        var request = Assert.Single(before.VisibleEdges).Mutation();
        request["confidence"] = 0.5;
        await MemoryGraph.Write(peer, "memory.link.put", request, CancellationToken.None);
        var (_, payload) = Assert.Single(peer.Writes);
        Assert.Equal("link", payload.String("id"));
        Assert.Equal("r1", payload.String("expectedRevision"));
        Assert.Equal(0.5, payload.GetProperty("confidence").GetDouble());
        Assert.Equal(3, payload.EnumerateObject().Count());
        var after = new MemoryGraph();
        after.Append(Page([Node("a"), Node("b")], [Edge("b", "r2")]));
        Assert.Equal("r2", Assert.Single(after.VisibleEdges).Revision);
        Assert.Equal("r1", Assert.Single(before.VisibleEdges).Revision);
    }

    private sealed class Peer(bool admin) : IOperatorConnection
    {
        public ManagementGrant ManagementGrant { get; } = new(null, "operator", admin ? ["operator.admin"] : ["operator.read"],
            ["memory.link.put", "memory.link.remove"]);
        public List<(string Method, JsonElement Payload)> Writes { get; } = [];
        public bool Allows(string method) => admin;
        public bool SupportsEvent(string name) => false;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            Writes.Add((method, JsonSerializer.SerializeToElement(parameters)));
            return Task.FromResult(JsonSerializer.SerializeToElement(new { edge = Edge("b", "r2") }));
        }
        public Task SubscribeAsync(string[] events, CancellationToken cancel) => throw new NotSupportedException();
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
    }
}
