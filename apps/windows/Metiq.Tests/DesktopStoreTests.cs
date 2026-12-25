using System.Diagnostics;
using System.Runtime.Versioning;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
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

    private DesktopStore Open(bool authenticated = true, int? maxPages = null, long retentionBytes = 100L * 1024 * 1024) =>
        DesktopStore.Open(CacheRoot, binding, authenticated ? binding : null, true, Vault, maxPages, retentionBytes);

    public void Dispose() => Directory.Delete(root, recursive: true);

    private static System.Text.Json.JsonElement Json(string raw) =>
        System.Text.Json.JsonSerializer.Deserialize<System.Text.Json.JsonElement>(raw);
    private static readonly System.Text.Json.JsonElement EditBase = Json("\"" + new string('a', 64) + "\"");
    private static readonly System.Text.Json.JsonElement EditSchema = Json("""
        {"schemaVersion":1,"fields":[
            {"path":"storage.encrypt","type":"bool","editable":true,"sensitive":false},
            {"path":"agent.default_model","type":"string","editable":true,"sensitive":false},
            {"path":"providers.openai.api_key","type":"string","editable":false,"sensitive":true}]}
        """);

    [WindowsCacheFact]
    public async Task PendingEditorsAreOnlineOnlyWhenStorageIsDisabled()
    {
        Directory.CreateDirectory(root);
        var profile = new NativeProfile(1, binding.Profile.ToString(), "local", "ws://127.0.0.1:3210/ws", binding.Credential.ToString());
        var storage = new DesktopStorageLifecycle(root, profile, Vault);
        Assert.False(storage.Enabled);
        Assert.Null(storage.PendingDevice);
        Assert.Equal(JsonValueKind.Undefined, (await storage.ReadEditorSnapshotAsync(DesktopSnapshotKind.ConfigSchema)).ValueKind);
        Assert.Equal(JsonValueKind.Undefined, (await storage.ReadEditorSnapshotAsync(DesktopSnapshotKind.Tasks)).ValueKind);
        await Assert.ThrowsAsync<InvalidOperationException>(() => storage.UsePendingEditsAsync(binding.Device, edits => edits.List()));
    }

    [WindowsCacheFact]
    public void PendingEditNeverAutoApplies()
    {
        using var store = Open();
        var edits = new DesktopPendingEdits(store, binding);
        var row = edits.Save(new("task"), Json("1"), Json("""{"title":"base"}"""), Json("""{"title":"mine"}"""), 1);
        var review = Assert.Single(edits.ReviewOnConnect(2, (method, _) => {
            Assert.Equal("tasks.get", method);
            return Json("""{"task":{"task_id":"task","revision":2,"title":"theirs"}}""");
        }));
        Assert.Equal(row.Id, review.Id);
        Assert.Equal("conflict", review.State);
        edits.Revise(review, ["title"], 3, Json("2"), Json("""{"title":"theirs"}"""));
        Assert.Equal("applied", edits.Submit(Assert.Single(edits.List()), 4, (method, _) => {
            Assert.Equal("tasks.update", method);
            return Json("""{"task":{"task_id":"task","revision":3}}""");
        }).State);
    }

    [WindowsCacheFact]
    public void PendingEditMergesPerTarget()
    {
        using var store = Open();
        var edits = new DesktopPendingEdits(store, binding);
        var config = DesktopPendingEdits.Target.Config;
        var first = edits.Save(config, EditBase, Json("""{"storage.encrypt":true}"""), Json("""{"storage.encrypt":false}"""), 1, EditSchema);
        var merged = edits.Save(config, EditBase, Json("""{"storage.encrypt":false,"agent.default_model":"old"}"""),
            Json("""{"storage.encrypt":true,"agent.default_model":"new"}"""), 2, EditSchema);
        var task = edits.Save(new("task-a"), Json("7"), Json("""{"title":"old"}"""), Json("""{"title":"new"}"""), 3);
        edits.Save(new("task-b"), Json("3"), Json("{}"), Json("""{"title":"other"}"""), 4);
        Assert.Equal(3, edits.List().Count);
        Assert.Equal(first.Id, merged.Id);
        Assert.True(merged.Body.GetProperty("originals").GetProperty("storage.encrypt").GetBoolean());
        Assert.Throws<ArgumentException>(() => edits.Save(config, EditBase, Json("{}"),
            Json("""{"providers.openai.api_key":"canary"}"""), 5, EditSchema));
        Assert.Throws<InvalidOperationException>(() => edits.Submit(first, 6, (_, _) => throw new Exception("stale draft dispatched")));
        int writes = 0;
        var applied = edits.Submit(merged, 7, (method, parameters) =>
        {
            if (method == "config.desktopSchema") return EditSchema;
            writes++;
            Assert.Equal("config.desktopPatch", method);
            var body = System.Text.Json.JsonSerializer.SerializeToElement(parameters);
            Assert.Equal(EditBase.GetString(), body.GetProperty("baseHash").GetString());
            Assert.Equal("defer", body.GetProperty("restart").GetString());
            Assert.False(body.TryGetProperty("originals", out _));
            Assert.Equal(2, body.GetProperty("changes").GetArrayLength());
            Assert.Equal("submitting", edits.List()[0].State);
            return Json("""{"ok":true,"hash":"new","restart_pending":true}""");
        });
        Assert.Equal(1, writes);
        Assert.Equal(new DesktopPendingEdits.Outcome("applied", true), applied);
        var conflict = edits.Submit(task, 8, (method, parameters) =>
        {
            Assert.Equal("tasks.update", method);
            var body = System.Text.Json.JsonSerializer.SerializeToElement(parameters);
            Assert.Equal(7, body.GetProperty("expected_revision").GetInt32());
            Assert.Equal("task-a", body.GetProperty("task_id").GetString());
            throw new GatewayException("INVALID_REQUEST") { RemoteDetails = Json("""{"resource":"task:task-a","current_version":8}""") };
        });
        Assert.Equal("conflict", conflict.State);
        edits.Discard(merged.Id);
        var stale = edits.Save(config, EditBase, Json("""{"storage.encrypt":true}"""), Json("""{"storage.encrypt":false}"""), 9, EditSchema);
        var configConflict = edits.Submit(stale, 10, (method, _) =>
        {
            if (method == "config.desktopSchema") return EditSchema;
            Assert.Equal("config.desktopPatch", method);
            throw new GatewayException("INVALID_REQUEST") { RemoteDetails = Json("""{"resource":"config"}""") };
        });
        Assert.Equal("conflict", configConflict.State);
    }

    [WindowsCacheFact]
    public void PendingEditIndeterminateReconcilesByValue()
    {
        foreach (bool matches in new[] { true, false })
        {
            var target = new DesktopPendingEdits.Target(matches ? "task-a" : "task-b");
            using (var store = Open())
            {
                var edits = new DesktopPendingEdits(store, binding);
                var edit = edits.Save(target, Json("1"), Json("{}"), Json("""{"title":"new","dependencies":[]}"""), 1);
                Assert.Equal("submitting", edits.Submit(edit, 2, (method, _) =>
                {
                    Assert.Equal("tasks.update", method);
                    throw new GatewayException("indeterminate");
                }).State);
            }
            using var reopened = Open(authenticated: false);
            var recovered = new DesktopPendingEdits(reopened, binding);
            Assert.Throws<GatewayException>(() => recovered.Reconcile(target, 3, (_, _) => throw new GatewayException("closed")));
            var result = recovered.Reconcile(target, 4, (method, _) =>
            {
                Assert.Equal("tasks.get", method);
                return System.Text.Json.JsonSerializer.SerializeToElement(new
                {
                    task = new { task_id = target.TaskId, title = matches ? "new" : "old", revision = 2 }
                });
            });
            Assert.Equal(matches ? "applied" : "conflict", result.State);
        }
    }

    [WindowsCacheFact]
    public void PendingEditSchemaChangedDoesNotWrite()
    {
        using var store = Open();
        var edits = new DesktopPendingEdits(store, binding);
        var row = edits.Save(DesktopPendingEdits.Target.Config, EditBase, Json("""{"agent.default_model":"old"}"""),
            Json("""{"agent.default_model":"canary"}"""), 1, EditSchema);
        var result = edits.Submit(row, 2, (method, _) =>
        {
            Assert.Equal("config.desktopSchema", method);
            return Json("""{"schemaVersion":1,"fields":[{"path":"agent.default_model","type":"string","sensitive":true,"editable":true}]}""");
        });
        Assert.Equal("failed", result.State);
        var saved = Assert.Single(edits.List());
        Assert.Equal("schema_changed", saved.FailureCode);
        Assert.Equal("agent.default_model", saved.Body.GetProperty("invalid_fields")[0].GetString());
        Assert.Empty(saved.Body.GetProperty("changes").EnumerateArray());
    }

    [WindowsCacheFact]
    public async Task SavedProjectionOpensBeforeDial()
    {
        var profile = NativeProfile.Create("ws://127.0.0.1:3210/ws", remote: false);
        var seed = new DesktopStorageLifecycle(root, profile, Vault);
        await seed.SetEnabledAsync(true);
        await seed.SaveProjectionAsync("device", DesktopSnapshotKind.Sessions, "", JsonSerializer.SerializeToElement(
            new[] { new { key = "s", cachePolicy = "allowed" } }), default);
        await seed.SaveProjectionAsync("device", DesktopSnapshotKind.History, "s", JsonSerializer.SerializeToElement(
            new[] { new { text = "saved", role = "user" } }), default);
        await seed.CloseAsync();
        var reader = new DesktopStorageLifecycle(root, profile, Vault);
        var dialed = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var socket = new TaskCompletionSource<IOperatorConnection>(TaskCreationOptions.RunContinuationsAsynchronously);
        var owner = new DaemonContext(profile, (_, cancel) =>
        {
            dialed.SetResult();
            return socket.Task.WaitAsync(cancel);
        }, storage: reader);
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(10));
        try
        {
            owner.Start();
            await dialed.Task.WaitAsync(deadline.Token);
            Assert.True(owner.SessionsSaved);
            var window = new WorkspaceState();
            window.Navigate(owner, new(Route.Chat, "s"));
            await window.LoadHistoryAsync(deadline.Token);
            Assert.True(window.HistorySaved);
            Assert.True(window.CanSend);
            Assert.Equal("saved", HistoryProjection.Messages(window.History).Single().String("text"));
        }
        finally { await owner.StopAsync().WaitAsync(deadline.Token); }
    }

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
    public async Task OutboxAmbiguousNeverReplaysAfterProcessDeath()
    {
        Directory.CreateDirectory(root);
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(30));
        Process Start(string phase)
        {
            var info = new ProcessStartInfo(Environment.GetEnvironmentVariable("DOTNET_HOST_PATH") ?? "dotnet")
            {
                UseShellExecute = false,
                RedirectStandardInput = true,
                RedirectStandardOutput = true,
                RedirectStandardError = true
            };
            foreach (string arg in new[] { Path.Combine(AppContext.BaseDirectory, "Metiq.Conformance.dll"),
                         "outbox-child", root, binding.Profile.ToString(), binding.Credential.ToString(), phase })
                info.ArgumentList.Add(arg);
            return Process.Start(info) ?? throw new InvalidOperationException("Unable to launch outbox fixture");
        }
        static async Task Stop(Process child)
        {
            if (!child.HasExited) child.Kill();
            await child.WaitForExitAsync();
        }
        string? id;
        using (var sender = Start("send"))
        {
            try
            {
                id = await sender.StandardOutput.ReadLineAsync(deadline.Token);
                Assert.True(Guid.TryParse(id, out _), "Sender did not reach transport: " +
                    (id is null ? await sender.StandardError.ReadToEndAsync(deadline.Token) : id));
                sender.Kill();
                await sender.WaitForExitAsync(deadline.Token);
                Assert.NotEqual(0, sender.ExitCode);
            }
            finally { await Stop(sender); }
        }
        using var recovery = Start(id!);
        try
        {
            await recovery.WaitForExitAsync(deadline.Token);
            Assert.True(recovery.ExitCode == 0, await recovery.StandardError.ReadToEndAsync(deadline.Token));
        }
        finally { await Stop(recovery); }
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
    public void OutboxClassifiesRejection()
    {
        using var store = Open();
        var outbox = new DesktopOutbox(store, binding);
        foreach (var code in new string?[] { "INVALID_REQUEST", "NOT_LINKED", "UNAVAILABLE", null })
        {
            var session = code ?? "transport";
            var id = outbox.Enqueue(session, "hello", null, true);
            outbox.Drain(binding, new HashSet<string> { session }, false, (method, _) =>
            {
                Assert.Equal("chat.submit", method);
                return new(null, RpcErrorCode: code);
            });
            bool failed = code is "INVALID_REQUEST" or "NOT_LINKED";
            Assert.Equal(failed ? DesktopOutbox.State.Failed : DesktopOutbox.State.Ambiguous,
                Assert.Single(store.OutboxRows(binding), row => row.Session == session).State);
            var reason = store.PendingEditTransaction(binding, (db, txn) =>
            {
                using var cmd = db.CreateCommand();
                cmd.Transaction = txn;
                cmd.CommandText = "SELECT failure_code FROM outbox WHERE message_id=$id AND receipt IS NULL";
                cmd.Parameters.AddWithValue("$id", id.ToString());
                return cmd.ExecuteScalar();
            });
            Assert.Equal(failed ? (object?)code : DBNull.Value, reason);
        }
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
    public void CacheRetentionCountsDiskFiles()
    {
        const long cap = 176 * 1024;
        using var store = Open(retentionBytes: cap);
        int Execute(string sql) => store.PendingEditTransaction(binding, (db, txn) =>
        {
            using var cmd = db.CreateCommand();
            cmd.Transaction = txn;
            cmd.CommandText = sql;
            return Convert.ToInt32(cmd.ExecuteScalar());
        });
        Execute("INSERT INTO local_pref VALUES ('draft','keep'); INSERT INTO pending_edit VALUES ('id','task','target','{}','draft',1,1,NULL)");
        store.EnqueueText(binding, "old", """{"sessionKey":"old","text":"keep"}""", false, true, 1);
        string body = JsonSerializer.Serialize(new { source = "session", projection = new[] { new string('x', 64 * 1024) } });
        store.Snapshot(binding, DesktopSnapshotKind.History, "old", false, true, 1, body);
        store.Snapshot(binding, DesktopSnapshotKind.History, "new", false, true, 2, body);
        long[] sizes = new[] { "cache.db", "cache.db-wal", "cache.db-shm" }
            .Select(name => new FileInfo(Path.Combine(CacheRoot, binding.Slot, name)).Length).ToArray();
        Assert.True(sizes.Sum() <= cap);
        Assert.Equal(0L, sizes[1]);
        Assert.Null(store.Snapshot(binding, DesktopSnapshotKind.History, "old", false, true, 3));
        Assert.Equal(body, store.Snapshot(binding, DesktopSnapshotKind.History, "new", false, true, 4));
        Assert.Equal(3, Execute("SELECT (SELECT count(*) FROM local_pref)+(SELECT count(*) FROM pending_edit)+(SELECT count(*) FROM outbox)"));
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
