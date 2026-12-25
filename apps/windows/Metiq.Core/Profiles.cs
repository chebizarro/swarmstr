using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Text.Json.Serialization;
using System.Runtime.Versioning;
using Json.Schema;

namespace Metiq;

public sealed record NativeProfile(
    [property: JsonPropertyName("schema_version")] int Version,
    [property: JsonPropertyName("id")] string Id,
    [property: JsonPropertyName("transport")] string Transport,
    [property: JsonPropertyName("endpoint")] string Endpoint,
    [property: JsonPropertyName("credential_ref")] string CredentialRef,
    [property: JsonPropertyName("peer_pubkey"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] string? Peer = null)
{
    private static readonly JsonSchema Schema = LoadSchema();
    private static JsonSchema LoadSchema()
    {
        using var stream = typeof(NativeProfile).Assembly.GetManifestResourceStream("Metiq.Core.native-profile.schema.json")!;
        using var reader = new StreamReader(stream);
        return JsonSchema.FromText(reader.ReadToEnd());
    }

    public static NativeProfile Parse(string json)
    {
        try
        {
            using var doc = JsonDocument.Parse(json);
            var fields = doc.RootElement.EnumerateObject().Select(p => p.Name).ToArray();
            if (fields.Length != fields.Distinct(StringComparer.Ordinal).Count() ||
                !Schema.Evaluate(JsonNode.Parse(json)).IsValid)
                throw new InvalidDataException("Invalid profile.");
            return doc.RootElement.Deserialize<NativeProfile>()!;
        }
        catch (Exception e) when (e is JsonException or InvalidOperationException or ArgumentException)
        {
            throw new InvalidDataException("Invalid profile.");
        }
    }

    public static NativeProfile Create(string endpoint, bool remote) => Parse(JsonSerializer.Serialize(
        new NativeProfile(remote ? 2 : 1, Guid.NewGuid().ToString(), remote ? "wss" : "local",
            endpoint, Guid.NewGuid().ToString())));

    public const string FipsUnavailable = "FIPS is unavailable: no verified host FIPS transport. Pair a separate WSS profile for remote access.";

    public Uri GatewayUri()
    {
        _ = Parse(JsonSerializer.Serialize(this));
        if (Transport is not ("local" or "wss" or "fips"))
            throw new NotSupportedException("This profile is not available as a Windows gateway.");
        if (!Uri.TryCreate(Endpoint, UriKind.Absolute, out var uri) || uri.Port is <= 0 or > 65535 ||
            Endpoint.Split('/').Any(segment => segment is "." or ".."))
            throw new InvalidDataException("Invalid gateway address.");
        if (Transport == "fips")
        {
            if (!System.Net.IPAddress.TryParse(uri.DnsSafeHost, out var host) ||
                !FipsPeerAddress.Matches(Peer!, host))
                throw new InvalidDataException("Invalid FIPS profile or peer address mismatch.");
            throw new NotSupportedException(FipsUnavailable);
        }
        return uri;
    }
}

public sealed class ProfileStore
{
    private readonly string? root;
    private readonly Dictionary<string, NativeProfile> profiles = new(StringComparer.Ordinal);

    public ProfileStore(string? root = null)
    {
        this.root = root;
        if (root is null) return;
        LocalFiles.EnsureDirectory(root);
        foreach (int version in new[] { 1, 2 })
        {
            var directory = DirectoryFor(version);
            LocalFiles.EnsureDirectory(directory);
            if (Directory.EnumerateDirectories(directory).Any())
                throw new InvalidDataException("Unexpected nested profile directory.");
            foreach (var file in Directory.EnumerateFiles(directory, "*.json"))
            {
                LocalFiles.RefuseReparsePoint(file);
                if (new FileInfo(file).Length > 8192)
                    throw new InvalidDataException("Profile exceeds storage limit.");
                var profile = NativeProfile.Parse(File.ReadAllText(file));
                if (profile.Version != version || Path.GetFileNameWithoutExtension(file) != profile.Id ||
                    !profiles.TryAdd(profile.Id, profile))
                    throw new InvalidDataException("Conflicting or misplaced profile.");
            }
        }
    }

    private string DirectoryFor(int version) => Path.Combine(root!, version == 1 ? "Profiles" : "Profiles-v2");
    public IEnumerable<NativeProfile> All => profiles.Values;
    public NativeProfile? Find(string id) => profiles.GetValueOrDefault(id);
    public string? Selected
    {
        get
        {
            if (root is null) return null;
            var path = Path.Combine(root, "selected");
            if (!File.Exists(path)) return null;
            LocalFiles.RefuseReparsePoint(path);
            if (new FileInfo(path).Length != 36) return null;
            var id = File.ReadAllText(path);
            return profiles.ContainsKey(id) ? id : null;
        }
    }
    public void Select(string id)
    {
        if (root is not null && profiles.ContainsKey(id))
            LocalFiles.Write(Path.Combine(root, "selected"), Encoding.UTF8.GetBytes(id), true);
    }
    public void Save(NativeProfile profile)
    {
        var data = JsonSerializer.SerializeToUtf8Bytes(profile);
        _ = NativeProfile.Parse(Encoding.UTF8.GetString(data));
        if (profiles.TryGetValue(profile.Id, out var previous))
        {
            if (previous != profile) throw new InvalidDataException("Trust binding is immutable.");
            return;
        }
        if (root is not null)
            LocalFiles.Write(Path.Combine(DirectoryFor(profile.Version), profile.Id + ".json"), data, false);
        profiles.Add(profile.Id, profile);
    }
    public void Remove(string id)
    {
        if (!profiles.TryGetValue(id, out var profile)) return;
        if (root is not null) File.Delete(Path.Combine(DirectoryFor(profile.Version), id + ".json"));
        profiles.Remove(id);
    }
}

internal static class LocalFiles
{
    internal static void RefuseReparsePoint(string path)
    {
        if ((File.GetAttributes(path) & FileAttributes.ReparsePoint) != 0)
            throw new IOException("Reparse points are not supported in app state.");
    }
    internal static void EnsureDirectory(string path)
    {
        Directory.CreateDirectory(path);
        RefuseReparsePoint(path);
    }
    internal static void Write(string path, byte[] contents, bool overwrite)
    {
        var temporary = Path.Combine(Path.GetDirectoryName(path)!, Guid.NewGuid().ToString() + ".tmp");
        try
        {
            using (var file = new FileStream(temporary, FileMode.CreateNew, FileAccess.Write, FileShare.None))
            {
                file.Write(contents);
                file.Flush(flushToDisk: true);
            }

            File.Move(temporary, path, overwrite);
        }
        finally { File.Delete(temporary); }
    }
}

public sealed class Credential(byte[] seed, string token)
{
    internal byte[] Seed { get; } = seed;
    internal string Token { get; } = token;
}

public interface IDeviceVault
{
    Credential? Read(NativeProfile profile, string role);
    void WriteNew(NativeProfile profile, string role, Credential value);
}

[SupportedOSPlatform("windows")]
public sealed partial class DpapiVault : IDeviceVault
{
    private readonly string root;
    public DpapiVault(string appState)
    {
        root = Path.Combine(appState, "DeviceVault");
        LocalFiles.EnsureDirectory(root);
    }

    private (string Path, byte[] Binding) Slot(NativeProfile profile, string role)
    {
        _ = profile.GatewayUri();
        if (role is not ("operator" or "node")) throw new ArgumentException("Invalid role.");
        string slot = $"{profile.Id}.{profile.CredentialRef}.{role}";
        return (Path.Combine(root, slot + ".dpapi"), Encoding.UTF8.GetBytes($"{slot}|{profile.Transport}|{profile.Endpoint}"));
    }

    public Credential? Read(NativeProfile profile, string role)
    {
        var (path, binding) = Slot(profile, role);
        try
        {
            LocalFiles.RefuseReparsePoint(path);
            if (new FileInfo(path).Length > 32768) throw new CryptographicException();
            var plaintext = ProtectedData.Unprotect(File.ReadAllBytes(path), binding, DataProtectionScope.CurrentUser);
            try
            {
                var token = Encoding.UTF8.GetString(plaintext.AsSpan(32));
                if (string.IsNullOrWhiteSpace(token)) throw new CryptographicException();
                return new Credential(plaintext[..32], token);
            }
            finally { CryptographicOperations.ZeroMemory(plaintext); }
        }
        catch (FileNotFoundException) { return null; }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException or CryptographicException or ArgumentException)
        { throw new GatewayException("vault-locked"); }
    }

    public void WriteNew(NativeProfile profile, string role, Credential value)
    {
        var (path, binding) = Slot(profile, role);
        var plaintext = new byte[32 + Encoding.UTF8.GetByteCount(value.Token)];
        try
        {
            value.Seed.CopyTo(plaintext, 0);
            Encoding.UTF8.GetBytes(value.Token, plaintext.AsSpan(32));
            LocalFiles.Write(path, ProtectedData.Protect(plaintext, binding, DataProtectionScope.CurrentUser), false);
        }
        finally { CryptographicOperations.ZeroMemory(plaintext); }
    }
}
