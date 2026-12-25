using System.Text.Json;
using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class ConnectionsTests
{
    [Fact]
    public void ManifestRejectsMissingMethodOrScope()
    {
        bool Gate(Func<string, bool> methods, Func<string, bool> scope) =>
            ConnectionActions.Allows("channels-read", "v0.1.0-alpha.11", "operator", methods, _ => true, scope);
        Assert.True(Gate(_ => true, scope => scope == "operator.read"));
        Assert.False(Gate(method => method != "channels.list", _ => true));
        Assert.False(Gate(_ => true, _ => false));
    }

    [Fact]
    public void LinkRepliesAndDestructiveControls()
    {
        var fixture = JsonSerializer.SerializeToElement(new { result = new { qr = "fixture-qr", pairing_code = "FIXTURE1" } });
        Assert.Equal(new byte[] { 137, 80, 78, 71, 13, 10, 26, 10 },
            ConnectionActions.QrPng(ConnectionActions.LinkValue(fixture, "whatsappweb.auth_qr"))[..8]);
        Assert.Equal("FIXTURE1", ConnectionActions.LinkValue(fixture, "whatsappweb.auth_pair_code"));
        Assert.Throws<GatewayException>(() => ConnectionActions.LinkValue(default, "whatsappweb.auth_qr"));
        var fake = new Fixture();
        Assert.True(ConnectionActions.CanDispatch(fake, "device-management", "device.pair.rename", false));
        foreach (var method in new[] { "device.pair.remove", "device.token.rotate", "device.token.revoke" })
        {
            Assert.False(ConnectionActions.CanDispatch(fake, "device-management", method, false));
            Assert.True(ConnectionActions.CanDispatch(fake, "device-management", method, true));
        }
        Assert.False(ConnectionActions.CanDispatch(fake, "device-management", "node.pair.remove", true));
    }

    [Fact]
    public async Task ChannelEventTriggersAnotherStatusRead()
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(10));
        var wire = new Fixture();
        var context = new DaemonContext(NativeProfile.Create("ws://127.0.0.1:1338/", false),
            (_, _) => Task.FromResult<IOperatorConnection>(wire));
        var observed = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        context.Changed += () =>
        {
            var revision = context.ConnectionSnapshot("channels.status").At("revision");
            if (revision.ValueKind == JsonValueKind.Number && revision.GetInt32() == 2)
                observed.TrySetResult();
        };
        context.Start();
        try
        {
            await wire.FirstRead.Task.WaitAsync(deadline.Token);
            Assert.Contains("channels.status.changed", wire.Names);
            wire.Feed.Writer.TryWrite(new("channels.status.changed", default));
            await observed.Task.WaitAsync(deadline.Token);
        }
        finally { await context.StopAsync(); }
    }

    private sealed class Fixture : IOperatorConnection
    {
        public readonly Channel<GatewayEvent> Feed = Channel.CreateUnbounded<GatewayEvent>();
        public readonly TaskCompletionSource FirstRead = new(TaskCreationOptions.RunContinuationsAsynchronously);
        public IReadOnlyList<string> Names = [];
        private int reads;
        public ChannelReader<GatewayEvent> Events => Feed.Reader;
        public Task<string> Completion => Task.FromResult("closed");
        public bool Allows(string method) => method != "sessions.list" && method != "exec.approval.list";
        public bool SupportsEvent(string name) => true;
        public bool AllowsConnectionFeature(string feature) => feature is "channels-live-status" or "device-management";
        public Task SubscribeAsync(string[] events, CancellationToken cancel) { Names = events; return Task.CompletedTask; }
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            if (method != "channels.status") return Task.FromResult(JsonSerializer.SerializeToElement(new { }));
            var snapshot = JsonSerializer.SerializeToElement(new { revision = ++reads });
            FirstRead.TrySetResult();
            return Task.FromResult(snapshot);
        }
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
    }
}
