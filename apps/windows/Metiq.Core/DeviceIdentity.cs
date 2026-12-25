using System.Globalization;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using Org.BouncyCastle.Crypto.Parameters;
using Org.BouncyCastle.Crypto.Signers;

namespace Metiq;

public sealed class DeviceIdentity(byte[] seed)
{
    private readonly Ed25519PrivateKeyParameters key = new(seed, 0);
    public static DeviceIdentity Create(out byte[] seed) => new(seed = RandomNumberGenerator.GetBytes(32));
    internal byte[] PublicKey => key.GeneratePublicKey().GetEncoded();
    public string Id => Convert.ToHexStringLower(SHA256.HashData(PublicKey));

    internal static string Base64Url(byte[] bytes) =>
        Convert.ToBase64String(bytes).TrimEnd('=').Replace('+', '-').Replace('/', '_');

    internal byte[] Sign(byte[] message)
    {
        var signer = new Ed25519Signer();
        signer.Init(true, key);
        signer.BlockUpdate(message, 0, message.Length);
        return signer.GenerateSignature();
    }

    internal static byte[] Preimage(JsonElement connect)
    {
        static string Value(JsonElement e, string name) => e.String(name)?.Trim() ?? "";
        static string LowerAscii(string s) => new(s.Select(c => c is >= 'A' and <= 'Z' ? (char)(c + 32) : c).ToArray());
        var client = connect.GetProperty("client");
        var device = connect.GetProperty("device");
        var auth = connect.GetProperty("auth");
        var credential = auth.String("bootstrapToken") ?? new[] { "token", "deviceToken", "password" }
            .Select(name => Value(auth, name)).FirstOrDefault(s => s.Length > 0) ?? "";
        var scopes = connect.At("scopes");
        return Encoding.UTF8.GetBytes(string.Join('|', "v3", Value(device, "id"), Value(client, "id"),
            Value(client, "mode"), connect.String("role") ?? "operator",
            scopes.ValueKind == JsonValueKind.Array ? string.Join(',', scopes.EnumerateArray().Select(s => s.GetString())) : "",
            device.GetProperty("signedAt").GetInt64().ToString(CultureInfo.InvariantCulture),
            credential, Value(device, "nonce"), LowerAscii(Value(client, "platform")), LowerAscii(Value(client, "deviceFamily"))));
    }

    internal object Connect(string nonce, string role, string[] scopes, string credentialField, string credential, int min, int max)
    {
        var auth = new Dictionary<string, string> { ["nonce"] = nonce, [credentialField] = credential };
        var client = new { id = "cli", version = "windows-foundation", platform = "Windows", deviceFamily = "WinUI", mode = "local" };
        var id = Id;
        var signedAt = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var unsigned = JsonSerializer.SerializeToElement(new { client, role, scopes, auth, device = new { id, signedAt, nonce } });
        var device = new { id, publicKey = Base64Url(PublicKey), signedAt, nonce, signature = Base64Url(Sign(Preimage(unsigned))) };
        return new { minProtocol = min, maxProtocol = max, client, role, scopes, auth, device };
    }
}

internal static class JsonFields
{
    internal static JsonElement At(this JsonElement e, string name) =>
        e.ValueKind == JsonValueKind.Object && e.TryGetProperty(name, out var value) ? value : default;
    internal static string? String(this JsonElement e, string name) =>
        e.At(name) is { ValueKind: JsonValueKind.String } value ? value.GetString() : null;
    internal static string[] Strings(this JsonElement e) =>
        e.ValueKind == JsonValueKind.Array ? e.EnumerateArray().Select(x =>
            x.ValueKind == JsonValueKind.String && !string.IsNullOrEmpty(x.GetString())
                ? x.GetString()! : throw new GatewayException("protocol")).ToArray() : throw new GatewayException("protocol");
}
