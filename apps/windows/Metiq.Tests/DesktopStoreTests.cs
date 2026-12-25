using System.Runtime.Versioning;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json.Nodes;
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
    public async Task OutboxActionsRespectDispatchBoundary()
    {
        var profile = NativeProfile.Create("ws://127.0.0.1:3210/ws", remote: false);
        var lifecycle = new DesktopStorageLifecycle(root, profile, Vault);
        await lifecycle.SetEnabledAsync(true);
        var queued = Assert.Single(await lifecycle.EnqueueAsync("device", "s", "old"));
        var (edit, editedRows) = await lifecycle.ActAsync("device", "s", queued.Id, OutboxRowAction.Edit, " edited ");
        Assert.True(edit.Applied);
        Assert.Equal("edited", Assert.Single(editedRows).Text);
        Assert.False((await lifecycle.ActAsync("device", "wrong", queued.Id, OutboxRowAction.Dismiss, null)).Result.Applied);
        Assert.False((await lifecycle.ActAsync("device", "s", queued.Id, OutboxRowAction.CopyToDraft, null)).Result.Applied);
        await lifecycle.CloseAsync();
        var current = new DesktopCacheBinding(Guid.Parse(profile.Id), Guid.Parse(profile.CredentialRef), "device", "operator");
        using (var store = DesktopStore.Open(Path.Combine(root, "DesktopCache"), current, null, true, Vault))
        {
            var row = Assert.Single(store.OutboxRows(current));
            Assert.Equal(queued.Id, row.Id);
            Assert.True(store.AdvanceOutbox(current, row, DesktopOutbox.State.Sending, 1));
            Assert.False(store.EditQueuedOutbox(current, "s", row.Id, "too late", 2));
            Assert.False(store.DismissOutbox(current, "s", row.Id));
            Assert.Null(store.CopyOutboxDraft(current, "s", row.Id));
            Assert.True(store.AdvanceOutbox(current, row with { State = DesktopOutbox.State.Sending }, DesktopOutbox.State.Ambiguous, 3));
        }
        var (copy, copiedRows) = await lifecycle.ActAsync("device", "s", queued.Id, OutboxRowAction.CopyToDraft, null);
        Assert.True(copy.Applied);
        Assert.Equal("edited", copy.Draft);
        Assert.True(Assert.Single(copiedRows).CanCopy);
        Assert.False((await lifecycle.ActAsync("device", "s", queued.Id, OutboxRowAction.Edit, "too late")).Result.Applied);
        var (dismiss, remaining) = await lifecycle.ActAsync("device", "s", queued.Id, OutboxRowAction.Dismiss, null);
        Assert.True(dismiss.Applied);
        Assert.Empty(remaining);
        await lifecycle.CloseAsync();
    }

    [WindowsCacheFact]
    public async Task OutboxStorageEnablementAndPurge()
    {
        var local = NativeProfile.Create("ws://127.0.0.1:3210/ws", remote: false);
        var remote = NativeProfile.Create("wss://example.test/ws", remote: true);
        var owned = new DesktopStorageLifecycle(root, local, Vault);
        var other = new DesktopStorageLifecycle(root, remote, Vault);
        Assert.False(owned.Enabled);
        await other.RecordManagedServiceAsync("managed");
        Assert.False(other.Enabled);
        await other.SetEnabledAsync(true);
        Assert.True(other.Enabled);
        await owned.RecordManagedServiceAsync("managed");
        Assert.True(owned.Enabled);
        await owned.EnqueueAsync("authenticated-device", "s", "hello");
        var key = new DesktopCacheBinding(Guid.Parse(local.Id), Guid.Parse(local.CredentialRef), "authenticated-device", "operator");
        Assert.NotNull(Vault.ReadKey(key.Slot));
        await owned.SetEnabledAsync(false);
        Assert.False(owned.Enabled);
        Assert.Null(Vault.ReadKey(key.Slot));
        Assert.False(Directory.Exists(Path.Combine(root, "DesktopCache", key.Slot)));
    }

    [WindowsCacheFact]
    public void OutboxOlderDaemonUsesLegacyComposer()
    {
        Directory.CreateDirectory(root);
        Assert.False(DaemonContext.UsesOutbox(true, false, true));
        Assert.False(DaemonContext.UsesOutbox(false, true, true));
        Assert.True(DaemonContext.UsesOutbox(true, true, true));
    }

    [WindowsCacheFact]
    public void OutboxCommitBeforeSend()
    {
        using var store = Open();
        var outbox = new DesktopOutbox(store, binding);
        Guid id = outbox.Enqueue("s", "hello", null, true);
        Assert.Equal(DesktopOutbox.State.Queued, Assert.Single(store.OutboxRows(binding)).State);
        outbox.Drain(binding, new HashSet<string> { "s" }, false, (method, parameters) =>
        {
            Assert.Equal("chat.submit", method);
            Assert.Equal(id.ToString(), parameters["clientMessageId"]?.GetValue<string>());
            Assert.Equal(DesktopOutbox.State.Sending, Assert.Single(store.OutboxRows(binding)).State);
            return new(new JsonObject
            {
                ["clientMessageId"] = id.ToString(), ["sessionKey"] = "s",
                ["state"] = "accepted", ["runId"] = "run"
            });
        });
        Assert.Empty(store.OutboxRows(binding));
    }

    [WindowsCacheFact]
    public void OutboxAmbiguousNeverReplays()
    {
        Guid id;
        using (var store = Open())
        {
            id = new DesktopOutbox(store, binding).Enqueue("s", "hello", null, true);
            Assert.True(store.AdvanceOutbox(binding, Assert.Single(store.OutboxRows(binding)),
                DesktopOutbox.State.Sending, 1));
        }
        using var reopened = Open(authenticated: false);
        var outbox = new DesktopOutbox(reopened, binding);
        int requests = 0;
        for (int i = 0; i < 2; i++)
            outbox.Drain(binding, new HashSet<string> { "s" }, true, (method, parameters) =>
            {
                requests++;
                Assert.Equal("chat.submitStatus", method);
                Assert.Equal(id.ToString(), parameters["clientMessageId"]?.GetValue<string>());
                return new(new JsonObject { ["clientMessageId"] = id.ToString(), ["state"] = "notFound" });
            });
        Assert.Equal(2, requests);
        Assert.Equal(DesktopOutbox.State.Ambiguous, Assert.Single(reopened.OutboxRows(binding)).State);
    }

    [WindowsCacheFact]
    public void OutboxProfileSwitchDoesNotRetarget()
    {
        using var store = Open();
        var outbox = new DesktopOutbox(store, binding);
        outbox.Enqueue("s", "hello", null, true);
        var other = binding with { Profile = Guid.NewGuid() };
        outbox.Drain(other, new HashSet<string> { "s" }, true,
            (_, _) => throw new InvalidOperationException("Wrong profile dispatched"));
        Assert.Equal(DesktopOutbox.State.Queued, Assert.Single(store.OutboxRows(binding)).State);
    }

    [WindowsCacheFact]
    public void OutboxTransitionTable()
    {
        // This test also runs on the native SQLCipher test lane.
        using var store = Open();
        int[] allowed = [2, 29, 0, 0, 12];
        foreach (var from in Enum.GetValues<DesktopOutbox.State>())
        foreach (var to in Enum.GetValues<DesktopOutbox.State>())
            Assert.Equal((allowed[(int)from] & (1 << (int)to)) != 0, DesktopOutbox.Permits(from, to));
    }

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
