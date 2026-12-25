using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class WakeWordTests
{
    private sealed class Device : IWakeCapture
    {
        public Channel<byte[]> Input { get; } = Channel.CreateUnbounded<byte[]>();
        public bool Capturing { get; private set; }
        public Task OpenWakeCapture(CancellationToken cancel) => Task.CompletedTask;
        public ChannelReader<byte[]> StartWakeCapture() { Capturing = true; return Input.Reader; }
        public void Dispose() { Capturing = false; Input.Writer.TryComplete(); }
    }

    private sealed class Detector : IWakeDetector
    {
        public TaskCompletionSource<byte[]> Local { get; } = new(TaskCreationOptions.RunContinuationsAsynchronously);
        public bool Detect(byte[] pcm)
        {
            Local.TrySetResult(pcm);
            return pcm[0] == 2;
        }
        public void Dispose() { }
    }

    [Fact]
    public async Task WakeWordAudioStaysOnDevice()
    {
        var device = new Device();
        var detector = new Detector();
        var wake = new WakeListener(() => device, () => detector, () => { });
        var activated = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        wake.Bind(new object(), 1, () =>
        {
            if (device.Capturing) activated.TrySetException(new InvalidOperationException("Capture not closed on handoff"));
            else activated.TrySetResult();
        });
        wake.SetLocked(false);
        Assert.False(device.Capturing);
        wake.SetEnabled(true);
        byte[] pcm = [1, 0];
        Assert.True(device.Input.Writer.TryWrite(pcm));
        Assert.Equal(pcm, await detector.Local.Task.WaitAsync(TimeSpan.FromSeconds(5)));
        Assert.False(activated.Task.IsCompleted);
        Assert.True(device.Input.Writer.TryWrite([2, 0]));
        await activated.Task.WaitAsync(TimeSpan.FromSeconds(5));
        Assert.False(device.Capturing);
        Assert.False(wake.Listening);
        wake.SetEnabled(false);
    }

    [Fact]
    public void WakeWordStopsWhenLocked()
    {
        List<Device> opened = [];
        var wake = new WakeListener(() =>
        {
            var device = new Device();
            opened.Add(device);
            return device;
        }, () => new Detector(), () => { });
        wake.Bind(new object(), 1, () => throw new InvalidOperationException("Locked capture activated Talk"));
        wake.SetEnabled(true);
        Assert.Empty(opened);
        wake.SetLocked(false);
        Assert.True(Assert.Single(opened).Capturing);
        wake.SetLocked(true);
        Assert.False(opened[0].Capturing);
        Assert.False(opened[0].Input.Writer.TryWrite([2, 0]));
        Assert.False(wake.Listening);
        wake.SetLocked(false);
        Assert.Equal(2, opened.Count);
        Assert.True(opened[1].Capturing);
        wake.SetEnabled(false);
        wake.SetLocked(true);
        wake.SetLocked(false);
        Assert.Equal(2, opened.Count);
        Assert.False(opened[1].Capturing);
    }
}
