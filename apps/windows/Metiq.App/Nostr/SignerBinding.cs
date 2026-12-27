using System.Security.Cryptography;
using System.Text;

namespace Metiq.App.Nostr;

internal sealed class SignerVault(string desktopRoot)
{
    private static readonly byte[] Entropy = "Metiq.Nostr.Bunker.v1"u8.ToArray();
    private readonly string directory = Path.Combine(desktopRoot, "nostr-signer");
    private string Slot => Path.Combine(directory, "bunker.dpapi");

    internal void Save(byte[] binding)
    {
        LocalFiles.EnsureDirectory(directory);
        LocalFiles.Write(Slot, ProtectedData.Protect(binding, Entropy, DataProtectionScope.CurrentUser), overwrite: false);
    }

    internal byte[] Load()
    {
        LocalFiles.RefuseReparsePoint(directory);
        LocalFiles.RefuseReparsePoint(Slot);
        return ProtectedData.Unprotect(File.ReadAllBytes(Slot), Entropy, DataProtectionScope.CurrentUser);
    }

    internal void Forget()
    {
        if (!Directory.Exists(directory)) return;
        LocalFiles.RefuseReparsePoint(directory);
        File.Delete(Slot);
    }
}

internal static class SignerBinding
{
    internal const string Permissions = "get_public_key";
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
        var binding = vault.Load();
        try
        {
            if (binding.Length <= KeySize || binding[KeySize - 1] != 0)
                throw new InvalidDataException("Invalid saved signer binding.");
            var key = binding[..KeySize];
            try { return Confirm(Encoding.UTF8.GetString(binding.AsSpan(KeySize)), key, cancel); }
            finally { CryptographicOperations.ZeroMemory(key); }
        }
        finally { CryptographicOperations.ZeroMemory(binding); }
    }

    private static string Confirm(string uri, byte[] key, CancellationToken cancel)
    {
        cancel.ThrowIfCancellationRequested();
        Facade.RequireAbi();
        var status = Facade.Bunker(uri, key, TimeoutMs, out var signer);
        using (signer)
        {
            Facade.Check(status);
            _ = Facade.Take(Facade.Connect(signer, Permissions, out var result), result);
            cancel.ThrowIfCancellationRequested();
            return Identity(signer);
        }
    }

    internal static string Identity(Facade.Signer signer)
    {
        var key = Facade.Take(Facade.PublicKey(signer, out var result), result);
        if (key.Length != 64 || !key.All(Uri.IsHexDigit)) throw new InvalidDataException("Invalid signer identity.");
        return key;
    }
}
