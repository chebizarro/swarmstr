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

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task TalkBargeInFlushesPlayback(bool speech)
    {
        List<string> trace = [];
        var device = new FakeAudio(trace);
        var relay = new TalkRelay(new Peer(trace), device, "voice");
        var audio = new GatewayEvent("talk.session.audio", JsonSerializer.SerializeToElement(new
        { sessionId = "voice", audioBase64 = "AAE=", format = "pcm16" }));
        Assert.True(relay.Handle(audio));
        Assert.Single(device.Queue);
        var vad = new TalkVAD();
        var pcm = new byte[1920];
        var format = new TalkFormat(24000, 1);
        if (speech)
        {
            Assert.False(relay.DetectSpeech(vad, pcm, format, 0.5));
            for (int i = 0; i < 960; i++)
                System.Buffers.Binary.BinaryPrimitives.WriteInt16LittleEndian(pcm.AsSpan(i * 2), (short)(i % 80 < 40 ? 4000 : -4000));
            Assert.True(relay.DetectSpeech(vad, pcm, format, 0.5));
        }
        await relay.Interrupt(CancellationToken.None);
        Assert.False(relay.DetectSpeech(vad, pcm, format, 0.5));
        await relay.Interrupt(CancellationToken.None);
        Assert.True(relay.Handle(audio));
        Assert.Empty(device.Queue);
        Assert.Equal(new[] { "play", "flush", "talk.session.cancelOutput" }, trace);
    }

    [Fact]
    public async Task TalkToggleConflictFallsBackAndSecondPressEndsTurn()
    {
        Assert.Contains("F8", TalkHotkey.Register(0, _ => throw new InvalidOperationException()));
        Assert.Contains("F8", TalkHotkey.Register(3, key => { Assert.Equal((uint)'3', key); return false; }));
        Assert.Contains("again to end", TalkHotkey.Register(7, key => key == '7'));
        List<string> trace = [];
        var relay = new TalkRelay(new Peer(trace), new FakeAudio(trace), "voice");
        var shortcut = new TalkHotkey();
        Task SetTurn(bool pressed) => pressed ? relay.StartTurn(CancellationToken.None) : relay.EndTurn(CancellationToken.None);
        await shortcut.Press(false, SetTurn);
        await shortcut.Press(true, SetTurn);
        Assert.Equal(new[] { "talk.session.startTurn", "talk.session.endTurn" }, trace);
        trace.Clear();
        await SetTurn(true); // F8 started a turn without arming the global toggle.
        await shortcut.Press(true, SetTurn);
        Assert.False(shortcut.Held);
        Assert.Equal(new[] { "talk.session.startTurn", "talk.session.endTurn" }, trace);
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
