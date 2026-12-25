using System.Threading.Channels;

namespace Metiq;

public interface IWakeCapture : IDisposable
{
    Task OpenWakeCapture(CancellationToken cancel);
    ChannelReader<byte[]> StartWakeCapture();
}

public interface IWakeDetector : IDisposable
{
    bool Detect(byte[] pcm);
}

// Owned by the UI dispatcher. Buffered mic data is given only to the local
// detector. The activation delegate has no audio or transcript parameter.
public sealed class WakeListener(Func<IWakeCapture> capture, Func<IWakeDetector> detector,
    Action changed)
{
    private CancellationTokenSource? run;
    private IWakeCapture? microphone;
    private (object Owner, long Generation)? target;
    private Action? activate;
    private bool unlocked;
    public bool Enabled { get; private set; }
    public bool Listening { get; private set; }
    public bool Unavailable { get; private set; }

    public void SetEnabled(bool value)
    {
        if (Enabled == value) return;
        Enabled = value;
        if (value) Reconcile(); else Stop();
    }

    public void SetLocked(bool locked)
    {
        if (unlocked == !locked) return;
        unlocked = !locked;
        if (locked) Stop(); else Reconcile();
    }

    public void Bind(object? owner, long generation, Action? action)
    {
        (object, long)? next = owner is null ? null : (owner, generation);
        if (target.Equals(next)) return;
        Stop();
        target = next;
        activate = action;
        Reconcile();
    }

    private void Reconcile()
    {
        if (!Enabled || !unlocked || target is null || run is not null) return;
        var lease = run = new CancellationTokenSource();
        _ = Listen(lease);
    }

    private async Task Listen(CancellationTokenSource lease)
    {
        IWakeCapture? device = null;
        bool published = false;
        try
        {
            Unavailable = false;
            using var local = detector();
            device = capture();
            await device.OpenWakeCapture(lease.Token);
            if (run != lease) return;
            microphone = device;
            published = true;
            var reader = device.StartWakeCapture();
            Listening = true;
            changed();
            await foreach (var pcm in reader.ReadAllAsync(lease.Token))
            {
                if (run != lease) return;
                if (!local.Detect(pcm)) continue;
                var accepted = activate;
                Stop();
                accepted?.Invoke();
                return;
            }
        }
        catch (Exception e) when (e is InvalidOperationException or IOException or OperationCanceledException or
                                  UnauthorizedAccessException or System.Runtime.InteropServices.COMException or
                                  DllNotFoundException or BadImageFormatException or EntryPointNotFoundException or GatewayException)
        {
            if (run == lease) Unavailable = true;
        }
        finally
        {
            // Stop disposes the active device synchronously; an open in flight
            // still owns its unpublished device until the OS finishes opening.
            if (!published) device?.Dispose();
            if (run == lease) Stop();
            lease.Dispose();
        }
    }

    private void Stop()
    {
        var lease = run;
        run = null;
        lease?.Cancel();
        microphone?.Dispose();
        microphone = null;
        if (Listening || Unavailable)
        {
            Listening = false;
            changed();
        }
    }
}
