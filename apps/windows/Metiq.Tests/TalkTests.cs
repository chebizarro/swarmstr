using System.Text.Json;
using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class TalkTests
{
    private sealed class FakeAudio(List<string> trace) : ITalkAudio
    {
        internal List<byte[]> Queue { get; } = [];
        public void Flush() { Queue.Clear(); trace.Add("flush"); }
        public void Play(byte[] pcm) { Queue.Add(pcm); trace.Add("play"); }
    }

    private sealed class Peer(List<string> trace) : IOperatorConnection
    {
        public bool Allows(string method) => true;
        public bool SupportsEvent(string name) => true;
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public List<byte[]> Chunks { get; } = [];
        public Task SubscribeAsync(string[] events, CancellationToken cancel) => Task.CompletedTask;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            trace.Add(method);
            if (method == "talk.session.appendAudio")
                Chunks.Add(Convert.FromBase64String(JsonSerializer.SerializeToElement(parameters).GetProperty("audioBase64").GetString()!));
            return Task.FromResult(JsonSerializer.SerializeToElement(new { cancelled = true }));
        }
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
    }

    [Fact]
    public async Task TalkBargeInFlushesPlayback()
    {
        List<string> trace = [];
        var device = new FakeAudio(trace);
        var relay = new TalkRelay(new Peer(trace), device, "voice");
        var audio = new GatewayEvent("talk.session.audio", JsonSerializer.SerializeToElement(new
        { sessionId = "voice", audioBase64 = "AAE=", format = "pcm16" }));
        Assert.True(relay.Handle(audio));
        Assert.Single(device.Queue);
        await relay.Interrupt(CancellationToken.None);
        Assert.True(relay.Handle(audio));
        Assert.Empty(device.Queue);
        Assert.Equal(new[] { "play", "flush", "talk.session.cancelOutput" }, trace);
    }

    [Fact]
    public async Task TalkAudioNeverPersisted()
    {
        var peer = new Peer([]);
        var relay = new TalkRelay(peer, new FakeAudio([]), "voice");
        byte[] canary = Enumerable.Range(0, 40000).Select(n => (byte)(n % 251)).ToArray();
        await relay.Send(canary, CancellationToken.None);
        Assert.Equal(new[] { 32768, 7232 }, peer.Chunks.Select(c => c.Length));
        Assert.Equal(canary, peer.Chunks.SelectMany(c => c));
    }
}
