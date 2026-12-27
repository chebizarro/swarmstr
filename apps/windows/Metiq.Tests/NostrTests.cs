using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;
using Metiq.App.Nostr;
using Xunit;

namespace Metiq.Tests;

public sealed class NostrTests
{
    [Fact]
    public void SignerVaultEncryptsAndDoesNotOverwriteOrTouchGatewayCredentials()
    {
        if (!OperatingSystem.IsWindows()) return;
        var root = Directory.CreateTempSubdirectory();
        try
        {
            var slot = Path.Combine(root.FullName, "nostr-signer", "bunker.dpapi");
            var gateway = Path.Combine(root.FullName, "gateway-fixture");
            File.WriteAllText(gateway, "independent credential fixture");
            var vault = new SignerVault(root.FullName);
            byte[] binding = "private fixture binding"u8.ToArray();
            vault.Save(binding);
            Assert.DoesNotContain("private fixture binding", Encoding.UTF8.GetString(File.ReadAllBytes(slot)));
            Assert.Equal(binding, vault.Load());
            Assert.Throws<IOException>(() => vault.Save([1]));
            Assert.Equal(binding, vault.Load());
            vault.Forget();
            Assert.False(File.Exists(slot));
            Assert.Equal("independent credential fixture", File.ReadAllText(gateway));
        }
        finally { root.Delete(recursive: true); }
    }

#if METIQ_TEST_NOSTRC
    // Public fixture keys only. These cases exercise the ABI's native crypto paths,
    // not the missing NIP-46-backed relay-chat envelope admission policy.
    [Fact]
    public void FacadeConsumesSharedPrivateMessageVectors()
    {
        Facade.RequireAbi();
        using var json = JsonDocument.Parse(File.ReadAllBytes(Path.Combine(AppContext.BaseDirectory, "vectors", "private_message.json")));
        var sk = json.RootElement.GetProperty("recipient_secret").GetString()!;
        var cases = json.RootElement.GetProperty("cases");
        Assert.Equal(9, cases.GetArrayLength());
        foreach (var row in cases.EnumerateArray())
        {
            var wrap = row.GetProperty("wrap");
            var sealJson = row.GetProperty("seal_json").GetString()!;
            var rumorJson = row.GetProperty("rumor_json").GetString()!;
            var reject = row.GetProperty("reject_at").GetString()!;
            using var seal = JsonDocument.Parse(sealJson);
            using var rumor = JsonDocument.Parse(rumorJson);
            ExactPlain(wrap, sk, sealJson);
            ExactPlain(seal.RootElement, sk, rumorJson);
            var status = Facade.Unwrap(wrap.GetRawText(), sk, out var result);
            if (reject is "wrap_signature" or "seal_signature")
            {
                Facade.Free(result);
                Assert.NotEqual(0, status);
            }
            else
            {
                using var opened = JsonDocument.Parse(Facade.Take(status, result));
                Assert.Equal(seal.RootElement.GetProperty("id").GetString(), opened.RootElement.GetProperty("id").GetString());
            }
            if (row.GetProperty("profile").GetString() != "nip17") continue;
            var dm = Facade.DecryptDm(wrap.GetRawText(), sk, out var text, out var sender);
            if (reject.Length != 0)
            {
                Facade.Free(text);
                Facade.Free(sender);
                Assert.NotEqual(0, dm);
                continue;
            }
            try
            {
                Assert.Equal(0, dm);
                Assert.Equal(rumor.RootElement.GetProperty("content").GetString(), Marshal.PtrToStringUTF8(text));
                Assert.Equal(seal.RootElement.GetProperty("pubkey").GetString(), Marshal.PtrToStringUTF8(sender));
            }
            finally { Facade.Free(text); Facade.Free(sender); }
        }
    }

    private static void ExactPlain(JsonElement ev, string key, string expected)
    {
        var status = Facade.Decrypt(key, ev.GetProperty("pubkey").GetString()!, ev.GetProperty("content").GetString()!,
            out var text, out var len);
        try
        {
            Assert.Equal(0, status);
            var bytes = new byte[checked((int)len)];
            Marshal.Copy(text, bytes, 0, bytes.Length);
            Assert.Equal(Encoding.UTF8.GetBytes(expected), bytes);
        }
        finally { Facade.Free(text); }
    }
#endif
}
