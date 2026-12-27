using System.Runtime.InteropServices;
using System.Security.Cryptography;
using System.Text;

namespace Metiq.App.Nostr;

internal sealed class SignerVault(string desktopRoot)
{
    private static readonly byte[] Entropy = "Metiq.Nostr.Bunker.v1"u8.ToArray();
    private readonly string directory = Path.Combine(desktopRoot, "nostr-signer");
    private static readonly byte[] InviteEntropy = "Metiq.Nostr.Invite.v1"u8.ToArray();
    private static readonly object Gate = new();
    private string Slot => Path.Combine(directory, "bunker.dpapi");
    private string InviteSlot => Path.Combine(directory, "invite.dpapi");

    internal void Save(byte[] binding)
    {
        lock (Gate)
        {
            LocalFiles.EnsureDirectory(directory);
            if (HasInvite()) throw new IOException("Forget the saved signer first.");
            LocalFiles.Write(Slot, ProtectedData.Protect(binding, Entropy, DataProtectionScope.CurrentUser), overwrite: false);
        }
    }

    internal byte[] Load()
    {
        LocalFiles.RefuseReparsePoint(directory);
        LocalFiles.RefuseReparsePoint(Slot);
        return ProtectedData.Unprotect(File.ReadAllBytes(Slot), Entropy, DataProtectionScope.CurrentUser);
    }

    internal bool HasInvite()
    {
        if (!Directory.Exists(directory)) return false;
        LocalFiles.RefuseReparsePoint(directory);
        return SlotExists(InviteSlot);
    }

    private static bool SlotExists(string path)
    {
        try { LocalFiles.RefuseReparsePoint(path); return true; }
        catch (FileNotFoundException) { return false; }
    }

    // The protected record doubles as the revision: an in-flight await must not
    // recreate a forgotten invite or replace a newly created one.
    internal byte[] SaveInvite(Facade.Signer signer, byte[]? pending = null)
    {
        var rc = Facade.ExportInvite(signer, out var blob, out var length);
        byte[]? clear = null;
        try
        {
            Facade.Check(rc);
            if (blob == IntPtr.Zero || length is 0 or > 16384) throw new InvalidDataException("Invalid native invite state.");
            clear = new byte[checked((int)length + 1)];
            clear[0] = pending is null ? (byte)0 : (byte)1;
            Marshal.Copy(blob, clear, 1, (int)length);
            var record = ProtectedData.Protect(clear, InviteEntropy, DataProtectionScope.CurrentUser);
            lock (Gate)
            {
                LocalFiles.EnsureDirectory(directory);
                var hasInvite = SlotExists(InviteSlot);
                if (SlotExists(Slot) || (pending is not null && (!hasInvite || !File.ReadAllBytes(InviteSlot).AsSpan().SequenceEqual(pending))))
                    throw new IOException("The saved signer changed.");
                LocalFiles.Write(InviteSlot, record, overwrite: pending is not null);
            }
            return record;
        }
        finally
        {
            if (clear is not null) CryptographicOperations.ZeroMemory(clear);
            Facade.FreeSecret(blob, length);
        }
    }

    internal (Facade.Signer Signer, string? Uri, byte[] Record) ImportInvite(bool revealPending = false)
    {
        Facade.RequireAbi();
        LocalFiles.RefuseReparsePoint(directory);
        LocalFiles.RefuseReparsePoint(InviteSlot);
        if (new FileInfo(InviteSlot).Length > 32768) throw new InvalidDataException("Invalid saved invite size.");
        var record = File.ReadAllBytes(InviteSlot);
        var clear = ProtectedData.Unprotect(record, InviteEntropy, DataProtectionScope.CurrentUser);
        byte[]? blob = null;
        try
        {
            if (clear.Length < 2 || clear[0] > 1) throw new InvalidDataException("Invalid saved invite.");
            if (clear[0] == 0 && !revealPending) throw new InvalidOperationException("Signer pairing is pending.");
            blob = clear[1..];
            var rc = Facade.ImportInvite(blob, (uint)blob.Length, out var signer, out var uri);
            try
            {
                Facade.Check(rc);
                return (signer, clear[0] == 0 ? Marshal.PtrToStringUTF8(uri) ?? throw new InvalidDataException("Missing invite URI.") : null, record);
            }
            catch { signer.Dispose(); throw; }
            finally { Facade.FreeSecretString(uri); }
        }
        finally
        {
            CryptographicOperations.ZeroMemory(clear);
            if (blob is not null) CryptographicOperations.ZeroMemory(blob);
        }
    }

    internal void Forget()
    {
        lock (Gate)
        {
            if (!Directory.Exists(directory)) return;
            LocalFiles.RefuseReparsePoint(directory);
            File.Delete(InviteSlot);
            File.Delete(Slot);
        }
    }
}

internal static class SignerBinding
{
#if METIQ_EXPERIMENTAL_RELAY_CHAT
    internal const string Permissions = "get_public_key,nip44_decrypt,nip44_encrypt,sign_event:13,sign_event:22242";
#else
    internal const string Permissions = "get_public_key";
#endif
    internal const uint TimeoutMs = 15_000;
    private const int KeySize = 65; // NUL-terminated hex passed directly to the native ABI.

    internal static string Pair(SignerVault vault, string uri, CancellationToken cancel)
    {
        if (!uri.StartsWith("bunker://", StringComparison.Ordinal) || uri.Length > 4096 || uri.Contains('\0'))
            throw new ArgumentException("Expected a bunker link.");
        var raw = RandomNumberGenerator.GetBytes(32);
        var key = new byte[KeySize];
        var binding = new byte[KeySize + Encoding.UTF8.GetByteCount(uri)];
        try
        {
            ReadOnlySpan<byte> hex = "0123456789abcdef"u8;
            for (int i = 0; i < raw.Length; i++)
            {
                key[2 * i] = hex[raw[i] >> 4];
                key[2 * i + 1] = hex[raw[i] & 15];
            }
            var publicKey = Confirm(uri, key, cancel);
            key.CopyTo(binding, 0);
            Encoding.UTF8.GetBytes(uri, binding.AsSpan(KeySize));
            cancel.ThrowIfCancellationRequested();
            vault.Save(binding);
            return publicKey;
        }
        finally
        {
            CryptographicOperations.ZeroMemory(raw);
            CryptographicOperations.ZeroMemory(key);
            CryptographicOperations.ZeroMemory(binding);
        }
    }

    internal static string Reconnect(SignerVault vault, CancellationToken cancel)
    {
        using var signer = Open(vault, cancel);
        return Identity(signer);
    }

    internal static Facade.Signer Open(SignerVault vault, CancellationToken cancel)
    {
        cancel.ThrowIfCancellationRequested();
        Facade.RequireAbi();
        if (vault.HasInvite()) return vault.ImportInvite().Signer;
        var binding = vault.Load();
        try
        {
            if (binding.Length <= KeySize || binding[KeySize - 1] != 0)
                throw new InvalidDataException("Invalid saved signer binding.");
            var key = binding[..KeySize];
            try { return Connect(Encoding.UTF8.GetString(binding.AsSpan(KeySize)), key, cancel); }
            finally { CryptographicOperations.ZeroMemory(key); }
        }
        finally { CryptographicOperations.ZeroMemory(binding); }
    }

    private static string Confirm(string uri, byte[] key, CancellationToken cancel)
    {
        using var signer = Connect(uri, key, cancel);
        return Identity(signer);
    }

    private static Facade.Signer Connect(string uri, byte[] key, CancellationToken cancel)
    {
        cancel.ThrowIfCancellationRequested();
        Facade.RequireAbi();
        var status = Facade.Bunker(uri, key, TimeoutMs, out var signer);
        try
        {
            Facade.Check(status);
            _ = Facade.Take(Facade.Connect(signer, Permissions, out var result), result);
            cancel.ThrowIfCancellationRequested();
            return signer;
        }
        catch { signer.Dispose(); throw; }
    }

    internal static string Identity(Facade.Signer signer)
    {
        var key = Facade.Take(Facade.PublicKey(signer, out var result), result);
        if (key.Length != 64 || !key.All(Uri.IsHexDigit)) throw new InvalidDataException("Invalid signer identity.");
        return key;
    }
}
