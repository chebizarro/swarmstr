using System.Text.Json;
using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class MemoryTests
{
    [Fact]
    public void MemoryRecentViewRefreshesOnChange()
    {
        Dictionary<string, object> filters = new() { ["tags"] = new[] { "work" } };
        Assert.Equal("old", MemoryBrowser.Recent(filters, "old")["cursor"]);
        var refreshed = MemoryBrowser.Recent(filters, null);
        Assert.False(refreshed.ContainsKey("cursor"));
        Assert.Equal("recent", refreshed["order"]);
        Assert.Same(filters["tags"], refreshed["tags"]);
    }

    [Fact]
    public async Task MemoryPinTogglesInPlace()
    {
        var peer = new Peer();
        foreach (var pinned in new[] { true, false })
            await MemoryBrowser.Pin(peer, "version-1", "Exact text\n", pinned, CancellationToken.None);
        Assert.Equal(2, peer.Calls.Count);
        for (int i = 0; i < peer.Calls.Count; i++)
        {
            var (method, request) = peer.Calls[i];
            Assert.Equal("memory.put", method);
            Assert.Equal("version-1", request.String("id"));
            Assert.Equal("Exact text\n", request.String("text"));
            Assert.Equal(i == 0, request.GetProperty("pinned").GetBoolean());
        }
        peer.Supersede = true;
        await Assert.ThrowsAsync<GatewayException>(() =>
            MemoryBrowser.Pin(peer, "version-1", "Exact text\n", true, CancellationToken.None));
    }

    [Fact]
    public async Task MemoryForgetRequiresConfirmation()
    {
        var peer = new Peer();
        var target = new MemoryBrowser.ForgetTarget("version-1", "Project Notes", "rev", "main");
        Assert.Equal("Project Notes (version-1)", target.Label);
        Assert.Null(await MemoryBrowser.Forget(peer, target, false, true, CancellationToken.None));
        Assert.Null(await MemoryBrowser.Forget(peer, target, true, false, CancellationToken.None));
        Assert.Empty(peer.Calls);
        Assert.NotNull(await MemoryBrowser.Forget(peer, target, true, true, CancellationToken.None));
        var (method, request) = Assert.Single(peer.Calls);
        Assert.Equal("memory.record.forget", method);
        Assert.Equal("version-1", request.GetProperty("id").GetString());
        Assert.Equal("rev", request.GetProperty("expectedRevision").GetString());
        Assert.Equal("main", request.GetProperty("agentId").GetString());
        Assert.Equal(3, request.EnumerateObject().Count());
    }

    [Fact]
    public async Task ForgetDoesNotBypassTheAdvertisedScope()
    {
        var peer = new Peer { Allowed = false };
        var target = new MemoryBrowser.ForgetTarget("version-1", "Project Notes", null, null);
        await Assert.ThrowsAsync<GatewayException>(() => MemoryBrowser.Forget(peer, target, true, true, CancellationToken.None));
        Assert.Empty(peer.Calls);
        Assert.False(MemoryBrowser.Allows(peer, "memory.list"));
        Assert.False(MemoryBrowser.Allows(null, "memory.record.forget"));
    }

    private sealed class Peer : IOperatorConnection
    {
        public ManagementGrant ManagementGrant { get; } = new(null, "operator", ["operator.admin"], ["memory.record.forget", "memory.put"]);
        public bool Allowed { get; init; } = true;
        public List<(string Method, JsonElement Params)> Calls { get; } = [];
        public bool Supersede { get; set; }
        public bool Allows(string method) => Allowed && method is "memory.record.forget" or "memory.put";
        public bool SupportsEvent(string name) => false;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            Calls.Add((method, JsonSerializer.SerializeToElement(parameters)));
            if (method == "memory.put")
            {
                var pinned = Calls[^1].Params.GetProperty("pinned").GetBoolean();
                if (Supersede) return Task.FromResult(JsonSerializer.SerializeToElement(new
                    { record = new { id = "successor", pinned }, previousId = "version-1" }));
                return Task.FromResult(JsonSerializer.SerializeToElement(new { record = new { id = "version-1", pinned } }));
            }
            return Task.FromResult(JsonSerializer.SerializeToElement(new { id = "version-1", lineageId = "lineage-1", lineageForgotten = true }));
        }
        public Task SubscribeAsync(string[] events, CancellationToken cancel) => throw new NotSupportedException();
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
    }
}
