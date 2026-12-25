using SHA256 = System.Security.Cryptography.SHA256;
using System.Text.Json;
#if RUST
using Nostr.Sdk;
#elif NNOSTR
using NBitcoin.Secp256k1;
using NNostr.Client.Protocols;
#endif

Console.WriteLine($"Process architecture: {System.Runtime.InteropServices.RuntimeInformation.ProcessArchitecture}");
#if MARFUSIOS
Console.WriteLine(typeof(Nostr.Client.Client.NostrWebsocketClient).Assembly.FullName);
Console.WriteLine("NIP-44: NOT_RUN (no candidate API)");
return 0;
#elif RUST || NNOSTR
byte[] bytes = File.ReadAllBytes(args.Single());
if (!Convert.ToHexString(SHA256.HashData(bytes)).Equals(
    "269ed0f69e4c192512cc779e78c555090cebc7c785b609e338a62afc3ce25040", StringComparison.OrdinalIgnoreCase))
    throw new InvalidDataException("Unexpected NIP-44 vector checksum");
using var document = JsonDocument.Parse(bytes);
var v2 = document.RootElement.GetProperty("v2");
var valid = v2.GetProperty("valid");
var invalid = v2.GetProperty("invalid");
int failures = 0;
Run("published payload decrypt", valid.GetProperty("encrypt_decrypt"), row =>
{
    var (secret, peer) = KeyPair(row);
    return Decrypt(secret, peer, Field(row, "payload")) == Field(row, "plaintext");
});
#if NNOSTR
Run("fixed-nonce encrypt bytes", valid.GetProperty("encrypt_decrypt"), row =>
{
    var (secret, peer) = KeyPair(row);
    return Encrypt(secret, peer, Field(row, "plaintext"), Convert.FromHexString(Field(row, "nonce")))
        == Field(row, "payload");
});
#else
Console.WriteLine("fixed-nonce encrypt bytes: NOT_RUN (FFI nonce not exposed)");
#endif
Run("random-nonce round trip (not vector parity)", valid.GetProperty("encrypt_decrypt"), row =>
{
    var (secret, peer) = KeyPair(row);
    string plaintext = Field(row, "plaintext");
    return Decrypt(secret, peer, Encrypt(secret, peer, plaintext)) == plaintext;
});
var sample = valid.GetProperty("encrypt_decrypt")[0];
var (sampleSecret, samplePeer) = KeyPair(sample);
Run("reject invalid plaintext lengths", invalid.GetProperty("encrypt_msg_lengths"), row =>
    Reject(() => Encrypt(sampleSecret, samplePeer, new string('x', row.GetInt32()))));
Console.WriteLine("Remaining spec families: NOT_RUN (conversation/message keys, padding, long messages, invalid keys and payloads)");
return failures == 0 ? 0 : 1;

static string Field(JsonElement row, string name) => row.GetProperty(name).GetString()!;
static (string, string) KeyPair(JsonElement row) => (Field(row, "sec1"), Field(row, "sec2"));
static bool Reject(Func<string> operation)
{
    try { _ = operation(); return false; }
#if RUST
    catch (NostrSdkException) { return true; }
#else
    catch (Exception e) when (e.GetType() == typeof(Exception) && e.Message == "Invalid plaintext length") { return true; }
#endif
}
void Run(string name, JsonElement cases, Func<JsonElement, bool> check)
{
    int passed = 0;
    int index = 0;
    foreach (var row in cases.EnumerateArray())
    {
        try
        {
            if (check(row)) passed++;
            else Console.WriteLine($"FAIL {name}[{index}]: mismatch");
        }
        catch (Exception error)
        {
            Console.WriteLine($"FAIL {name}[{index}]: {error.GetType().Name}");
        }
        index++;
    }
    failures += index - passed;
    Console.WriteLine($"{name}: {passed}/{index}");
}
#if NNOSTR
static string Encrypt(string secret, string peer, string plain, byte[]? nonce = null)
{
    using var sk = ECPrivKey.Create(Convert.FromHexString(secret));
    using var other = ECPrivKey.Create(Convert.FromHexString(peer));
    return NIP44.Encrypt(sk, other.CreateXOnlyPubKey(), plain, nonce);
}
static string Decrypt(string secret, string peer, string payload)
{
    using var sk = ECPrivKey.Create(Convert.FromHexString(secret));
    using var other = ECPrivKey.Create(Convert.FromHexString(peer));
    return NIP44.Decrypt(sk, other.CreateXOnlyPubKey(), payload);
}
#else
static string Encrypt(string secret, string peer, string plain)
{
    using var sk = SecretKey.Parse(secret);
    using var other = Keys.Parse(peer);
    using var pk = other.PublicKey();
    return NostrSdkMethods.Nip44Encrypt(sk, pk, plain, Nip44Version.V2);
}
static string Decrypt(string secret, string peer, string payload)
{
    using var sk = SecretKey.Parse(secret);
    using var other = Keys.Parse(peer);
    using var pk = other.PublicKey();
    return NostrSdkMethods.Nip44Decrypt(sk, pk, payload);
}
#endif
#else
#error Set Candidate to MARFUSIOS, NNOSTR or RUST.
#endif
