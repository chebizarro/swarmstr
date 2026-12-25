using System.Runtime.Versioning;
using System.Security.Cryptography;
using System.Text;
using Microsoft.Data.Sqlite;
using Xunit;

namespace Metiq.Tests;

public sealed class WindowsCacheFactAttribute : FactAttribute
{
    public WindowsCacheFactAttribute()
    {
        if (!OperatingSystem.IsWindows()) Skip = "DPAPI cache requires Windows.";
    }
}

[SupportedOSPlatform("windows")]
public sealed class DesktopStoreTests : IDisposable
{
    private readonly string root = Path.Combine(Path.GetTempPath(), "metiq-cache-" + Guid.NewGuid());
    private readonly DesktopCacheBinding binding = new(Guid.NewGuid(), Guid.NewGuid(), "authenticated-device", "operator");
    private string CacheRoot => Path.Combine(root, "cache");
    private IDesktopCacheVault Vault => new DpapiVault(root).DesktopCacheKeys();

    private DesktopStore Open(bool authenticated = true, int? maxPages = null) =>
        DesktopStore.Open(CacheRoot, binding, authenticated ? binding : null, true, Vault, maxPages);

    public void Dispose() => Directory.Delete(root, recursive: true);

    [WindowsCacheFact]
    public void CacheLockedAndDiskFullPreserveDraft()
    {
        string original = new('d', 16_384);
        string draft = original;
        using (var store = Open(maxPages: 1))
        {
            var error = Assert.Throws<SqliteException>(() =>
            {
                store.EnqueueText(binding, "s", "{\"sessionKey\":\"s\",\"text\":\"" + draft + "\"}", false, true, 1);
                draft = "";
            });
            Assert.Equal(13, error.SqliteErrorCode); // SQLITE_FULL
            Assert.Null(store.Snapshot(binding, DesktopSnapshotKind.History, "s", false, true, 2));
        }

        // A DPAPI slot unreadable by this vault must not be silently replaced.
        string slot = Path.Combine(root, "DeviceVault", "desktop-cache-" + binding.Slot + ".dpapi");
        byte[] protectedKey = File.ReadAllBytes(slot);
        File.WriteAllBytes(slot, [1, 2, 3, 4]);
        Assert.ThrowsAny<CryptographicException>(() => Open(authenticated: false));
        Assert.Equal(new byte[] {1, 2, 3, 4}, File.ReadAllBytes(slot));
        File.WriteAllBytes(slot, protectedKey);
        Assert.Equal(original, draft);
        using var reopened = Open(authenticated: false);
        Assert.Null(reopened.Snapshot(binding, DesktopSnapshotKind.History, "s", false, true, 3));
    }

    [WindowsCacheFact]
    public void CacheRejectsIncognitoAndOtherPrincipal()
    {
        var other = binding with { Device = "other-device" };
        using var store = Open();
        Assert.Throws<InvalidOperationException>(() => DesktopStore.Open(CacheRoot, binding, other, true, Vault));
        foreach (var (principal, incognito, allowed) in
                 new[] { (other, false, true), (binding, true, true), (binding, false, false) })
        {
            Assert.Throws<InvalidOperationException>(() =>
                store.Snapshot(principal, DesktopSnapshotKind.History, "s", incognito, allowed, 1, "[]"));
            Assert.Throws<InvalidOperationException>(() =>
                store.Snapshot(principal, DesktopSnapshotKind.History, "s", incognito, allowed, 2));
        }
        store.Purge(DesktopCachePurge.Revocation);
        Assert.False(Directory.Exists(Path.Combine(CacheRoot, binding.Slot)));
        Assert.Null(Vault.ReadKey(binding.Slot));
        Assert.Throws<InvalidOperationException>(() => Open(authenticated: false));
    }

    [WindowsCacheFact]
    public void CacheDatabaseAndWALCanaries()
    {
        const string first = "METIQ_PLAINTEXT_DATABASE_CANARY";
        const string second = "METIQ_PLAINTEXT_WAL_CANARY";
        const string firstBody = """{"source":"a","projection":["METIQ_PLAINTEXT_DATABASE_CANARY"]}""";
        const string secondBody = """{"source":"b","projection":["METIQ_PLAINTEXT_WAL_CANARY"]}""";
        using (var store = Open())
            store.Snapshot(binding, DesktopSnapshotKind.History, "a", false, true, 1, firstBody);
        using var reopened = Open(authenticated: false);
        Assert.Equal(firstBody, reopened.Snapshot(binding, DesktopSnapshotKind.History, "a", false, true, 2));
        reopened.Snapshot(binding, DesktopSnapshotKind.History, "b", false, true, 3, secondBody);
        foreach (string file in new[] {"cache.db", "cache.db-wal"})
        {
            using var input = new FileStream(Path.Combine(CacheRoot, binding.Slot, file),
                FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete);
            byte[] bytes = new byte[input.Length];
            input.ReadExactly(bytes);
            Assert.True(bytes.Length > 4096);
            foreach (string canary in new[] {first, second, "SQLite format 3", "CREATE TABLE snapshot"})
                Assert.Equal(-1, bytes.AsSpan().IndexOf(Encoding.UTF8.GetBytes(canary)));
        }
    }
}
