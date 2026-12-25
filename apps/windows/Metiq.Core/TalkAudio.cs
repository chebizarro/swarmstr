using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public readonly record struct TalkFormat(uint Rate, uint Channels)
{
    public static TalkFormat? Parse(JsonElement value, bool output = false)
    {
        var encoding = value.String("encoding");
        if (output && encoding == "none") return null;
        var rate = value.At("sampleRateHz");
        var channels = value.At("channels");
        if (encoding != "pcm16" || rate.ValueKind != JsonValueKind.Number ||
            !rate.TryGetUInt32(out var hz) || hz is < 8000 or > 96000 ||
            channels.ValueKind != JsonValueKind.Number ||
            !channels.TryGetUInt32(out var count) || count is < 1 or > 2)
            throw new GatewayException("audio-format");
        return new TalkFormat(hz, count);
    }
}

public interface ITalkAudio
{
    void Flush();
    void Play(byte[] pcm);
}

public sealed class TalkRelay(IOperatorConnection peer, ITalkAudio device, string id)
{
    private bool muted;
    public bool OutputCancelled => muted;
    private static readonly DesktopContract.FeatureRule Rule = DesktopContract.Features[DesktopContract.Feature.Feature_talk_relay];
    public static readonly string[] Events = ["talk.session.audio", "talk.session.transcript", "talk.session.closed"];
    public static bool Available(IOperatorConnection? peer) =>
        Management.Availability(peer, DesktopContract.Method.Method_talk_session_create, Rule) == ManagementAvailability.Available;

    public bool Handle(GatewayEvent item)
    {
        if (item.Payload.String("sessionId") != id) return true;
        if (item.Name == "talk.session.closed") return false;
        if (item.Name == "talk.session.audio" && !muted)
        {
            if (item.Payload.String("format") != "pcm16" || item.Payload.String("audioBase64") is not { } encoded)
                throw new GatewayException("audio-format");
            device.Play(Convert.FromBase64String(encoded));
        }
        return true;
    }

    public bool DetectSpeech(TalkVAD detector, byte[] pcm, TalkFormat format, double sensitivity) =>
        !muted && detector.Speech(pcm, format, sensitivity);

    public async Task Interrupt(CancellationToken cancel)
    {
        if (muted) return;
        muted = true;
        device.Flush();
        var reply = await peer.CallAsync(DesktopContract.Method.Method_talk_session_cancelOutput, new { session_id = id }, cancel);
        if (reply.At("cancelled").ValueKind != JsonValueKind.True) throw new GatewayException("audio-interrupt");
    }

    public Task<JsonElement> StartTurn(CancellationToken cancel) =>
        peer.CallAsync(DesktopContract.Method.Method_talk_session_startTurn, new { session_id = id }, cancel);

    public async Task EndTurn(CancellationToken cancel)
    {
        muted = false;
        await peer.CallAsync(DesktopContract.Method.Method_talk_session_endTurn, new { session_id = id }, cancel);
    }

    public async Task Send(byte[] bytes, CancellationToken cancel)
    {
        const int limit = 32 * 1024;
        for (int offset = 0; offset < bytes.Length; offset += limit)
            await peer.CallAsync(DesktopContract.Method.Method_talk_session_appendAudio, new
            {
                session_id = id,
                audioBase64 = Convert.ToBase64String(bytes, offset, Math.Min(limit, bytes.Length - offset))
            }, cancel);
    }
}

public sealed partial class DaemonContext
{
    public Task<IOperatorConnection> OpenTalkConnection(CancellationToken cancel) => dial(Profile, cancel);
}

public sealed class TalkVAD
{
    private int count, crossings, run, energy, previous;

    public bool Speech(ReadOnlySpan<byte> pcm, TalkFormat format, double sensitivity)
    {
        int stride = checked((int)format.Channels * 2);
        if (stride <= 0 || format.Rate < 100) return false;
        for (int i = 0; i + stride <= pcm.Length; i += stride)
        {
            int sample = System.Buffers.Binary.BinaryPrimitives.ReadInt16LittleEndian(pcm[i..]);
            energy += Math.Abs(sample);
            if ((sample < 0) != (previous < 0)) crossings++;
            previous = sample;
            if (++count < format.Rate / 100) continue;
            bool voiced = energy > count * (1800 - Math.Clamp(sensitivity, 0, 1) * 1500) && crossings is >= 1 and <= 65;
            count = crossings = energy = 0;
            run = voiced ? run + 1 : Math.Max(0, run - 1);
            if (run >= 4) return true;
        }
        return false;
    }
}
