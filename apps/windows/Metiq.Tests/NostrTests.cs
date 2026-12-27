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

    [Theory]
    [InlineData("\"seq\":1.0")]
    [InlineData("\"seq\":1,\"seq\":1")]
    [InlineData("\"seq\":9007199254740992")]
    [InlineData("\"seq\":1,\"approval\":true")]
    public void RunPayloadRejectsInvalidSequenceOrExtraFields(string fields)
    {
        var payload = "{\"v\":1,\"message_id\":\"msg\",\"session\":\"fixture\",\"run_id\":\"run\",\"state\":\"final\",\"text\":\"reply\"," + fields + "}";
        Assert.NotNull(Record.Exception(() => RelayChatWire.Run(payload, "fixture")));
    }

#if METIQ_TEST_NOSTRC
    [Fact]
    public void InviteRestoresFromProtectedStorageAndRejectsModifiedRecord()
    {
        Facade.RequireAbi();
        var root = Directory.CreateTempSubdirectory();
        var endpoint = Marshal.StringToCoTaskMemUTF8("wss://localhost:49151/");
        try
        {
            var vault = new SignerVault(root.FullName);
            var rc = Facade.Invite(ref endpoint, 1, SignerBinding.Permissions, "Metiq Test", out var signer, out var uri);
            string original;
            using (signer)
            {
                try
                {
                    Facade.Check(rc);
                    original = Marshal.PtrToStringUTF8(uri)!;
                    vault.SaveInvite(signer);
                }
                finally { Facade.FreeSecretString(uri); }
            }
            // A fresh vault and handle, with no running relay or signer.
            vault = new SignerVault(root.FullName);
            Assert.Throws<InvalidOperationException>(() => vault.ImportInvite());
            var restored = vault.ImportInvite(revealPending: true);
            using (restored.Signer) Assert.Equal(original, restored.Uri);
            var path = Path.Combine(root.FullName, "nostr-signer", "invite.dpapi");
            byte[] tampered = [.. restored.Record];
            tampered[^1] ^= 1;
            File.WriteAllBytes(path, tampered);
            Assert.Throws<System.Security.Cryptography.CryptographicException>(() => vault.ImportInvite(revealPending: true));
            vault.Forget();
            Assert.False(File.Exists(path));
        }
        finally
        {
            Marshal.FreeCoTaskMem(endpoint);
            root.Delete(recursive: true);
        }
    }

    [Fact]
    public void RemoteDecryptionAdmissionConsumesAllSharedVectors()
    {
        using var json = JsonDocument.Parse(File.ReadAllBytes(Path.Combine(AppContext.BaseDirectory, "vectors", "private_message.json")));
        var sk = json.RootElement.GetProperty("recipient_secret").GetString()!;
        foreach (var row in json.RootElement.GetProperty("cases").EnumerateArray())
        {
            var wrap = row.GetProperty("wrap");
            using var seal = JsonDocument.Parse(row.GetProperty("seal_json").GetString()!);
            using var rumor = JsonDocument.Parse(row.GetProperty("rumor_json").GetString()!);
            var kind = row.GetProperty("profile").GetString() switch { "chat_input" => 1450u, "chat_run" => 1451u, _ => 14u };
            var recipient = wrap.GetProperty("tags")[0][1].GetString()!;
            var author = seal.RootElement.GetProperty("pubkey").GetString()!;
            int decrypts = 0;
            string Decrypt(string peer, string cipher)
            {
                decrypts++;
                var rc = Facade.Decrypt(sk, peer, cipher, out var plain, out var length);
                try
                {
                    Facade.Check(rc);
                    return Marshal.PtrToStringUTF8(plain, (int)length)!;
                }
                finally { Facade.FreeSecret(plain, length); }
            }
            (string Id, string Content) Read() => RelayChatWire.Open(wrap, recipient, author, kind, 1760000000, Decrypt);
            var reject = row.GetProperty("reject_at").GetString();
            if (reject is "")
            {
                var opened = Read();
                Assert.Equal(rumor.RootElement.GetProperty("id").GetString(), opened.Id);
                Assert.Equal(rumor.RootElement.GetProperty("content").GetString(), opened.Content);
                Assert.Equal(2, decrypts);
            }
            else
            {
                var error = Record.Exception(() => Read());
                Assert.True(error is InvalidDataException or InvalidOperationException, $"Unexpected result for {reject}: {error}");
                Assert.Equal(reject switch { "wrap_signature" => 0, "seal_signature" or "seal_tags" => 1, _ => 2 }, decrypts);
            }
        }
    }

    // Public fixture keys only. Keep the original native crypto checks as well.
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
