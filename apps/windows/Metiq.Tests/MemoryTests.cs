using System.Text.Json;
using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class MemoryTests
{
    [Fact]
    public async Task MemoryForgetRequiresConfirmation()
    {
        var peer = new Peer();
        var target = new MemoryBrowser.Session("main", "agent:main:dm", "session-1", "Project Notes");
        Assert.Equal("Project Notes (agent:main:dm, session-1)", target.Label);
        Assert.Null(await MemoryBrowser.Forget(peer, target, false, true, CancellationToken.None));
        Assert.Null(await MemoryBrowser.Forget(peer, target, true, false, CancellationToken.None));
        Assert.Empty(peer.Calls);
        Assert.NotNull(await MemoryBrowser.Forget(peer, target, true, true, CancellationToken.None));
        var (method, request) = Assert.Single(peer.Calls);
        Assert.Equal("memory.forget", method);
        Assert.Equal("main", request.GetProperty("agentId").GetString());
        Assert.Equal("agent:main:dm", request.GetProperty("sessionKey").GetString());
        Assert.Equal("session-1", request.GetProperty("sessionId").GetString());
    }

    [Fact]
    public async Task ForgetDoesNotBypassTheAdvertisedScope()
    {
        var peer = new Peer { Allowed = false };
        var target = new MemoryBrowser.Session("main", "key", "session-1", "Project Notes");
        await Assert.ThrowsAsync<GatewayException>(() => MemoryBrowser.Forget(peer, target, true, true, CancellationToken.None));
        Assert.Empty(peer.Calls);
        Assert.False(MemoryBrowser.Allows(peer, "memory.list"));
        Assert.False(MemoryBrowser.Allows(null, "memory.forget"));
    }

    private sealed class Peer : IOperatorConnection
    {
        public ManagementGrant ManagementGrant { get; } = new(null, "operator", ["operator.admin"], ["memory.forget"]);
        public bool Allowed { get; init; } = true;
        public List<(string Method, JsonElement Params)> Calls { get; } = [];
        public bool Allows(string method) => Allowed && method == "memory.forget";
        public bool SupportsEvent(string name) => false;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            Calls.Add((method, JsonSerializer.SerializeToElement(parameters)));
            return Task.FromResult(JsonSerializer.SerializeToElement(new { status = "complete" }));
        }
        public Task SubscribeAsync(string[] events, CancellationToken cancel) => throw new NotSupportedException();
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
    }
}
