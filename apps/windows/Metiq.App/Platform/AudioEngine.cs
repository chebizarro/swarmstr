using System.Runtime.InteropServices;
using System.Threading.Channels;
using Windows.Foundation;
using Windows.Media;
using Windows.Media.Audio;
using Windows.Media.Capture;
using Windows.Media.Devices;
using Windows.Media.Effects;
using Windows.Media.MediaProperties;
using Windows.Media.Render;
using WinRT;

namespace Metiq.App;

internal sealed class AudioEngine : ITalkAudio, IWakeCapture, IDisposable
{
    [ComImport, Guid("5B0D3235-4DBA-4D44-865E-8F1D0E4FD04D"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    private unsafe interface IMemoryBufferByteAccess { void GetBuffer(out byte* data, out uint capacity); }

    private AudioGraph? graph;
    private AudioDeviceInputNode? microphone;
    private AudioFrameOutputNode? capture;
    private AudioFrameInputNode? playback;
    private AudioDeviceOutputNode? speaker;
    private Channel<byte[]>? turn;
    private readonly object captureGate = new();
    private readonly object playbackGate = new();
    private readonly HashSet<AudioFrame> playing = [];

    private TalkFormat? output;
    internal bool HasPlayback { get { lock (playbackGate) return playing.Count != 0; } }

    Task IWakeCapture.OpenWakeCapture(CancellationToken cancel) => Open(new TalkFormat(16000, 1), null, requireEchoCancellation: false, cancel: cancel);
    ChannelReader<byte[]> IWakeCapture.StartWakeCapture() => StartCapture();

    internal async Task Open(TalkFormat input, TalkFormat? render, bool requireEchoCancellation = true, CancellationToken cancel = default)
    {
        string endpoint = MediaDevice.GetDefaultAudioCaptureId(AudioDeviceRole.Communications);
        if (string.IsNullOrEmpty(endpoint)) throw new GatewayException("no-microphone");
        if (requireEchoCancellation)
        {
            var effects = AudioEffectsManager.CreateAudioCaptureEffectsManager(endpoint, MediaCategory.Communications, AudioProcessing.Default);
            if (!effects.GetAudioCaptureEffects().Any(effect => effect.AudioEffectType == AudioEffectType.AcousticEchoCancellation))
                throw new GatewayException("no-echo-cancellation");
        }
        var result = await AudioGraph.CreateAsync(new AudioGraphSettings(AudioRenderCategory.Communications));
        if (result.Status != AudioGraphCreationStatus.Success) throw new GatewayException("audio-graph");
        var active = graph = result.Graph;
        var endpointInfo = await Windows.Devices.Enumeration.DeviceInformation.CreateFromIdAsync(endpoint);
        cancel.ThrowIfCancellationRequested();
        var source = await active.CreateDeviceInputNodeAsync(MediaCategory.Communications,
            AudioEncodingProperties.CreatePcm(input.Rate, input.Channels, 16), endpointInfo);
        if (source.Status != AudioDeviceNodeCreationStatus.Success) throw new GatewayException("microphone-unavailable");
        microphone = source.DeviceInputNode;
        capture = active.CreateFrameOutputNode(AudioEncodingProperties.CreatePcm(input.Rate, input.Channels, 16));
        microphone.AddOutgoingConnection(capture);
        microphone.Stop();
        output = render;
        if (render is { } format)
        {
            var sink = await active.CreateDeviceOutputNodeAsync();
            if (sink.Status != AudioDeviceNodeCreationStatus.Success) throw new GatewayException("speaker-unavailable");
            speaker = sink.DeviceOutputNode;
            playback = active.CreateFrameInputNode(AudioEncodingProperties.CreatePcm(format.Rate, format.Channels, 16));
            playback.AddOutgoingConnection(speaker);
            playback.AudioFrameCompleted += Played;
        }
        active.QuantumStarted += OnQuantum;
        active.UnrecoverableErrorOccurred += (_, _) => StopCapture(new GatewayException("audio-device-changed"));
        cancel.ThrowIfCancellationRequested();
        active.Start();
    }

    internal ChannelReader<byte[]> StartCapture()
    {
        var buffers = Channel.CreateBounded<byte[]>(new BoundedChannelOptions(16) { SingleReader = true });
        lock (captureGate) turn = buffers;
        microphone!.Start();
        return buffers.Reader;
    }

    internal void StopCapture(Exception? failure = null)
    {
        lock (captureGate)
        {
            turn?.Writer.TryComplete(failure);
            turn = null;
        }
        microphone?.Stop();
    }

    private unsafe void OnQuantum(AudioGraph sender, object args)
    {
        lock (captureGate)
        {
            if (turn is null || capture is null) return;
            try
            {
                using var frame = capture.GetFrame();
                using var buffer = frame.LockBuffer(AudioBufferAccessMode.Read);
                using var reference = buffer.CreateReference();
                reference.As<IMemoryBufferByteAccess>().GetBuffer(out byte* address, out uint capacity);
                if (buffer.Length > capacity || buffer.Length > 32768) throw new GatewayException("audio-frame");
                if (buffer.Length > 0 && !turn.Writer.TryWrite(new ReadOnlySpan<byte>(address, (int)buffer.Length).ToArray()))
                    throw new GatewayException("audio-overflow");
            }
            catch (Exception ex) { turn.Writer.TryComplete(ex); }
        }
    }

    public unsafe void Play(byte[] pcm)
    {
        if (output is not { } format || playback is not { } node || pcm.Length == 0 ||
            pcm.Length % (format.Channels * 2) != 0 || node.QueuedSampleCount + (ulong)pcm.Length / (format.Channels * 2) > format.Rate * 2)
            throw new GatewayException("audio-playback");
        var frame = new AudioFrame((uint)pcm.Length);
        lock (playbackGate) playing.Add(frame);
        try
        {
            using (var buffer = frame.LockBuffer(AudioBufferAccessMode.Write))
            using (var reference = buffer.CreateReference())
            {
                reference.As<IMemoryBufferByteAccess>().GetBuffer(out byte* address, out uint capacity);
                if (capacity < pcm.Length) throw new GatewayException("audio-frame");
                pcm.AsSpan().CopyTo(new Span<byte>(address, pcm.Length));
                buffer.Length = (uint)pcm.Length;
            }
            node.AddFrame(frame);
        }
        catch
        {
            Release(frame);
            throw;
        }
    }

    private void Played(AudioFrameInputNode sender, AudioFrameCompletedEventArgs args) => Release(args.Frame);

    private void Release(AudioFrame frame)
    {
        lock (playbackGate)
        {
            if (!playing.Remove(frame)) return;
        }
        frame.Dispose();
    }

    private void ReleaseQueued()
    {
        AudioFrame[] frames;
        lock (playbackGate)
        {
            frames = playing.ToArray();
            playing.Clear();
        }
        foreach (var frame in frames) frame.Dispose();
    }

    public void Flush()
    {
        playback?.DiscardQueuedFrames();
        graph?.ResetAllNodes();
        ReleaseQueued();
    }

    public void Dispose()
    {
        if (graph is { } active)
        {
            active.QuantumStarted -= OnQuantum;
            active.Stop();
        }
        StopCapture();
        if (playback is { } outputNode)
        {
            outputNode.AudioFrameCompleted -= Played;
            outputNode.Dispose();
        }
        ReleaseQueued();
        speaker?.Dispose();
        capture?.Dispose();
        microphone?.Dispose();
        graph?.Dispose();
        graph = null;
    }
}
