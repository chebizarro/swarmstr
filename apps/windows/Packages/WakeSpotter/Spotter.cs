using System.Runtime.InteropServices;

namespace MetiqWake;

public sealed class Spotter : IDisposable
{
    private const string Library = "metiq-wake.dll";
    private static readonly string Package = Path.Combine(AppContext.BaseDirectory, "wake-spotter");
    private readonly Feed process;
    private readonly Close close;
    private nint module, decoder;

    [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
    private delegate nint Open([MarshalAs(UnmanagedType.LPUTF8Str)] string model, [MarshalAs(UnmanagedType.LPUTF8Str)] string dictionary);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
    private delegate int Feed(nint decoder, [In] byte[] bytes, nuint samples);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)]
    private delegate void Close(nint decoder);

    public static bool Available => File.Exists(Path.Combine(Package, Library));
    public Spotter()
    {
        module = NativeLibrary.Load(Path.Combine(Package, Library));
        try
        {
            var open = Symbol<Open>("wake_spotter_open");
            close = Symbol<Close>("wake_spotter_close");
            process = Symbol<Feed>("wake_spotter_feed");
            decoder = open(Path.Combine(Package, "acoustic"), Path.Combine(Package, "pronunciation.dict"));
            if (decoder == 0) throw new InvalidOperationException("Wake model could not be opened.");
        }
        catch { NativeLibrary.Free(module); throw; }
    }

    private T Symbol<T>(string name) where T : Delegate =>
        Marshal.GetDelegateForFunctionPointer<T>(NativeLibrary.GetExport(module, name));

    public bool Detect(byte[] pcm)
    {
        ObjectDisposedException.ThrowIf(decoder == 0, this);
        if (pcm.Length % 2 != 0) throw new InvalidOperationException("Invalid wake audio.");
        int result = process(decoder, pcm, (nuint)(pcm.Length / 2));
        return result >= 0 ? result > 0 : throw new InvalidOperationException("Wake detector failed.");
    }

    public void Dispose()
    {
        if (decoder == 0) return;
        close(decoder);
        decoder = 0;
        NativeLibrary.Free(module);
        module = 0;
    }
}
