using System.Runtime.CompilerServices;
using System.Runtime.InteropServices;
using Microsoft.Win32.SafeHandles;

namespace Metiq.App.Nostr;

internal static partial class Facade
{
    private const string Dll = "libnostr-facade.dll";
    private const DllImportSearchPath Search = DllImportSearchPath.AssemblyDirectory |
        DllImportSearchPath.UseDllDirectoryForDependencies | DllImportSearchPath.System32;
    private static readonly Lazy<bool> Abi = new(() => Version() == 1);
    internal static void RequireAbi()
    {
        if (!Abi.Value) throw new NotSupportedException("Signer facade ABI 1 is required.");
    }

    internal static void Check(int status)
    {
        // Native diagnostics can contain untrusted relay messages. Do not log or display them.
        if (status != 0) throw new InvalidOperationException("The signer or relay did not complete the operation.");
    }

    internal static string Take(int status, IntPtr output)
    {
        try
        {
            Check(status);
            return Marshal.PtrToStringUTF8(output) ?? throw new InvalidOperationException("Missing native result.");
        }
        finally { Free(output); }
    }

    internal sealed class Signer : SafeHandleZeroOrMinusOneIsInvalid
    {
        public Signer() : base(true) { }
        protected override bool ReleaseHandle() { FreeSigner(handle); return true; }
    }

    [LibraryImport(Dll, EntryPoint = "nf_abi_version")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial uint Version();

    [LibraryImport(Dll, EntryPoint = "nf_free")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial void Free(IntPtr value);

    [LibraryImport(Dll, EntryPoint = "nf_signer_free")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    private static partial void FreeSigner(IntPtr value);

    [LibraryImport(Dll, EntryPoint = "nf_signer_bunker", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int Bunker(string uri, byte[] key, uint timeoutMs, out Signer signer);

    [LibraryImport(Dll, EntryPoint = "nf_signer_connect", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int Connect(Signer signer, string permissions, out IntPtr result);

    [LibraryImport(Dll, EntryPoint = "nf_signer_invite", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int Invite(ref IntPtr relay, uint count, string permissions, string name,
        out Signer signer, out IntPtr uri);

    [LibraryImport(Dll, EntryPoint = "nf_signer_await")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int Await(Signer signer, uint timeoutMs, out IntPtr peer);

    [LibraryImport(Dll, EntryPoint = "nf_signer_get_public_key")]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int PublicKey(Signer signer, out IntPtr key);

    [LibraryImport(Dll, EntryPoint = "nf_nip44_decrypt", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int Decrypt(string secret, string peer, string cipher, out IntPtr text, out uint length);

    [LibraryImport(Dll, EntryPoint = "nf_nip59_unwrap", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int Unwrap(string json, string secret, out IntPtr seal);

    [LibraryImport(Dll, EntryPoint = "nf_nip17_unwrap", StringMarshalling = StringMarshalling.Utf8)]
    [DefaultDllImportSearchPaths(Search), UnmanagedCallConv(CallConvs = [typeof(CallConvCdecl)])]
    internal static partial int DecryptDm(string json, string secret, out IntPtr text, out IntPtr sender);
}
