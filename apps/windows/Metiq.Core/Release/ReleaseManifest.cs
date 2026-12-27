#nullable enable
using System;
using System.Collections.Generic;
using System.IO;
using System.Security.Cryptography;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace Metiq.Core.Release
{
    public sealed class ReleaseManifest
    {
        private sealed record Asset(string OS, string Arch, string Component, long Size, string Digest);
        private readonly Dictionary<string, Asset> assets = new(StringComparer.Ordinal);
        private readonly string tag;
        private ReleaseManifest(string tag) => this.tag = tag;

        public static ReleaseManifest VerifyPinned(byte[] manifest, byte[] signature, string tag, string? commit = null)
        {
            using var stream = typeof(ReleaseManifest).Assembly.GetManifestResourceStream("Metiq.ReleaseIdentity")
                ?? throw new InvalidOperationException("Missing embedded release identity");
            using var identity = JsonDocument.Parse(stream);
            var keys = new List<string>();
            foreach (var key in identity.RootElement.GetProperty("rsa_public_keys").EnumerateArray())
                keys.Add(key.GetString() ?? throw new InvalidDataException("Invalid pinned key"));
            return Verify(manifest, signature, tag, commit, keys.ToArray());
        }

        public static string[] PinnedWindowsSigners()
        {
            using var stream = typeof(ReleaseManifest).Assembly.GetManifestResourceStream("Metiq.ReleaseIdentity")
                ?? throw new InvalidOperationException("Missing embedded release identity");
            using var identity = JsonDocument.Parse(stream);
            var pins = new List<string>();
            foreach (var pin in identity.RootElement.GetProperty("windows_signer_sha256").EnumerateArray())
            {
                var digest = pin.GetString();
                if (!Matches(digest, "[0-9a-fA-F]{64}")) throw new InvalidDataException("Invalid Authenticode certificate pin");
                pins.Add(digest!);
            }
            return pins.ToArray();
        }

        // The rendered bootstrap passes its embedded pins. Never use mirror-provided keys.
        public static ReleaseManifest Verify(byte[] manifest, byte[] signature, string tag, string? commit, string[] pins)
        {
            if (pins.Length == 0) throw new InvalidOperationException("No pinned production RSA release keys");
            bool valid = false;
            foreach (string pin in pins)
            {
                using var rsa = RSA.Create();
                rsa.ImportFromPem(pin);
                if (rsa.KeySize < 2048) throw new InvalidDataException("Invalid pinned RSA key");
                valid |= rsa.VerifyData(manifest, signature, HashAlgorithmName.SHA256, RSASignaturePadding.Pkcs1);
            }
            if (!valid) throw new InvalidDataException("Bad release manifest signature");

            using var doc = JsonDocument.Parse(manifest);
            var root = doc.RootElement;
            Fields(root, "schema_version", "tag", "commit", "artifacts");
            Version(tag);
            string? manifestCommit = root.GetProperty("commit").GetString();
            if (root.GetProperty("schema_version").GetInt32() != 1 || tag != root.GetProperty("tag").GetString() ||
                !Matches(manifestCommit, "[0-9a-f]{40}") || (!string.IsNullOrEmpty(commit) && commit != manifestCommit))
                throw new InvalidDataException("Unexpected release manifest schema, tag or commit");

            var result = new ReleaseManifest(tag);
            var names = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
            foreach (var entry in root.GetProperty("artifacts").EnumerateArray())
            {
                Fields(entry, "name", "os", "arch", "component", "size", "sha256");
                string name = entry.GetProperty("name").GetString() ?? "";
                string os = entry.GetProperty("os").GetString() ?? "";
                string arch = entry.GetProperty("arch").GetString() ?? "";
                string component = entry.GetProperty("component").GetString() ?? "";
                long size = entry.GetProperty("size").GetInt64();
                string digest = entry.GetProperty("sha256").GetString() ?? "";
                if (!Matches(name, "[A-Za-z0-9][A-Za-z0-9._-]{0,254}") || name.Contains("..", StringComparison.Ordinal) ||
                    name.EndsWith(".", StringComparison.Ordinal) ||
                    Regex.IsMatch(name, @"^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)", RegexOptions.IgnoreCase | RegexOptions.CultureInvariant) ||
                    !names.Add(name) || !Matches(digest, "[0-9a-f]{64}") || size <= 0 ||
                    os is not ("linux" or "darwin" or "windows") || arch is not ("amd64" or "arm64") ||
                    component is not ("desktop" or "cli-daemon"))
                    throw new InvalidDataException($"Invalid or duplicate artifact: {name}");
                result.assets.Add(name, new Asset(os, arch, component, size, digest));
            }
            if (result.assets.Count == 0) throw new InvalidDataException("Missing release artifacts");
            return result;
        }

        private static bool Matches(string? value, string pattern) =>
            value != null && Regex.IsMatch(value, @"\A(?:" + pattern + @")\z", RegexOptions.CultureInvariant);

        private static void Fields(JsonElement element, params string[] fields)
        {
            var remaining = new HashSet<string>(fields, StringComparer.Ordinal);
            foreach (var field in element.EnumerateObject())
                if (!remaining.Remove(field.Name)) throw new InvalidDataException($"Unexpected or duplicate field: {field.Name}");
            if (remaining.Count != 0) throw new InvalidDataException("Missing manifest fields");
        }

        public void RequireAsset(string name, string os, string arch, string component)
        {
            if (!assets.TryGetValue(name, out var asset) || asset.OS != os || asset.Arch != arch || asset.Component != component)
                throw new InvalidDataException($"Missing or mismatched artifact: {name}");
        }

        public void VerifyAsset(string directory, string name, string os, string arch, string component)
        {
            RequireAsset(name, os, arch, component);
            var asset = assets[name];
            string path = Path.Combine(directory, name);
            if ((File.GetAttributes(path) & (FileAttributes.ReparsePoint | FileAttributes.Directory)) != 0)
                throw new InvalidDataException($"Artifact is not a regular file: {name}");
            using var file = File.OpenRead(path);
            if (file.Length != asset.Size || Convert.ToHexString(SHA256.HashData(file)).ToLowerInvariant() != asset.Digest)
                throw new InvalidDataException($"Size or checksum mismatch: {name}");
        }

        public void CheckUpgrade(string installed)
        {
            if (installed != "" && Compare(tag, installed) < 0)
                throw new InvalidDataException("Release would downgrade the installed version");
        }

        // Only call after an explicit user action, using a locally retained, reverified generation.
        public void CheckLocalRollback(string installed, string retainedTag)
        {
            if (tag != retainedTag || Compare(tag, installed) >= 0)
                throw new InvalidDataException("Not the retained prior generation");
        }

        public static void ValidateTag(string tag) => Version(tag);

        private static GroupCollection Version(string tag)
        {
            var match = Regex.Match(tag, @"\Av(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)(?:-(alpha|beta|rc)\.(0|[1-9][0-9]*))?\z");
            if (!match.Success || ("metiq-desktop--1.aarch64.rpm".Length + tag.Length - 1 > 255))
                throw new InvalidDataException("Unknown installed or release version");
            return match.Groups;
        }

        private static int Compare(string candidate, string installed)
        {
            var a = Version(candidate);
            var b = Version(installed);
            foreach (int index in new[] { 1, 2, 3, 4, 5 })
            {
                string x = a[index].Value, y = b[index].Value;
                if (index == 4)
                {
                    if (x == "") x = "stable";
                    if (y == "") y = "stable";
                }
                else if (x.Length != y.Length) return x.Length.CompareTo(y.Length);
                int result = string.CompareOrdinal(x, y);
                if (result != 0) return result;
            }
            return 0;
        }
    }
}
