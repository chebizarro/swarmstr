using System.Globalization;
using System.Runtime.Versioning;
using System.Security.Cryptography;
using System.Text;
using Microsoft.Data.Sqlite;

namespace Metiq;

internal sealed record DesktopCacheBinding(Guid Profile, Guid Credential, string Device, string Role)
{
    internal string Slot
    {
        get
        {
            if (string.IsNullOrEmpty(Device) || Role is not ("operator" or "node"))
                throw new ArgumentException("Invalid cache binding.");
            string tuple = string.Concat(new[] { Profile.ToString(), Credential.ToString(), Device, Role }
                .Select(value => Encoding.UTF8.GetByteCount(value).ToString(CultureInfo.InvariantCulture) + ":" + value));
            return Convert.ToHexStringLower(SHA256.HashData(Encoding.UTF8.GetBytes(tuple)));
        }
    }
}

internal interface IDesktopCacheVault
{
    byte[]? ReadKey(string slot);
    void CreateKey(string slot, byte[] key);
    void DeleteKey(string slot);
}

public sealed partial class DpapiVault
{
    internal IDesktopCacheVault DesktopCacheKeys() => new CacheKeys(root);

    private sealed class CacheKeys(string root) : IDesktopCacheVault
    {
        private string PathFor(string slot)
        {
            if (slot.Length != 64 || !slot.All(char.IsAsciiHexDigit)) throw new ArgumentException("Invalid cache slot.");
            return Path.Combine(root, "desktop-cache-" + slot + ".dpapi");
        }

        public byte[]? ReadKey(string slot)
        {
            string path = PathFor(slot);
            try
            {
                LocalFiles.RefuseReparsePoint(path);
                if (new FileInfo(path).Length > 4096) throw new CryptographicException();
                return ProtectedData.Unprotect(File.ReadAllBytes(path), Encoding.ASCII.GetBytes(slot),
                    DataProtectionScope.CurrentUser);
            }
            catch (FileNotFoundException) { return null; }
        }

        public void CreateKey(string slot, byte[] key) =>
            LocalFiles.Write(PathFor(slot), ProtectedData.Protect(key, Encoding.ASCII.GetBytes(slot),
                DataProtectionScope.CurrentUser), false);

        public void DeleteKey(string slot) => File.Delete(PathFor(slot));
    }
}

internal enum DesktopSnapshotKind { Sessions, History, Tasks, Config, ConfigSchema, Agents }
internal enum DesktopCachePurge { Removal, Replacement, Revocation, IdentityMismatch }

// Synchronous worker API: the non-UI namespace owner serializes calls and retains
// ownership across ordinary disconnects. No raw connection is exposed to UI code.
internal sealed class DesktopStore : IDisposable
{
    private readonly DesktopCacheBinding binding;
    private readonly IDesktopCacheVault vault;
    private readonly string directory;
    private readonly long retentionBytes;
    private SqliteConnection? connection;
    private static readonly Lazy<bool> Provider = new(() =>
    {
        SQLitePCL.raw.SetProvider(new SQLitePCL.SQLite3Provider_sqlcipher());
        SQLitePCL.raw.FreezeProvider();
        return true;
    });

    private DesktopStore(DesktopCacheBinding binding, IDesktopCacheVault vault, string directory, SqliteConnection db, long retentionBytes)
    {
        this.binding = binding;
        this.vault = vault;
        this.directory = directory;
        connection = db;
        this.retentionBytes = retentionBytes;
    }

    internal static DesktopStore Open(string root, DesktopCacheBinding binding, DesktopCacheBinding? authenticated,
        bool enabled, IDesktopCacheVault vault, int? maxPages = null, long retentionBytes = 100L * 1024 * 1024)
    {
        if (!enabled || (authenticated is not null && authenticated != binding))
            throw new InvalidOperationException("Cache policy does not authorize this binding.");

        _ = Provider.Value;
        using (var probe = new SqliteConnection("Data Source=:memory:;Pooling=False"))
        {
            probe.Open();
            CheckCipher(probe);
        }
        string slot = binding.Slot;
        string directory = Path.Combine(root, slot);
        string path = Path.Combine(directory, "cache.db");
        bool exists = File.Exists(path);
        byte[]? key = vault.ReadKey(slot);
        SqliteConnection? db = null;
        try
        {
            if (exists != (key is not null) || (key is null && authenticated is null))
                throw new InvalidOperationException("Missing cache key or authenticated initialization.");
            if (key is null)
            {
                LocalFiles.EnsureDirectory(root);
                Directory.CreateDirectory(directory);
                LocalFiles.RefuseReparsePoint(directory);
                key = RandomNumberGenerator.GetBytes(32);
                vault.CreateKey(slot, key);
            }
            else
            {
                LocalFiles.RefuseReparsePoint(directory);
                LocalFiles.RefuseReparsePoint(path);
            }
            if (key.Length != 32) throw new CryptographicException("Invalid cache key.");

            db = new SqliteConnection(new SqliteConnectionStringBuilder {
                DataSource = path, Mode = exists ? SqliteOpenMode.ReadWrite : SqliteOpenMode.ReadWriteCreate,
                Pooling = false
            }.ToString());
            db.Open();
            Exec(db, null, $"PRAGMA key = \"x'{Convert.ToHexString(key)}'\"");
            _ = Scalar(db, "SELECT count(*) FROM sqlite_master");
            Exec(db, null, "PRAGMA temp_store=MEMORY; PRAGMA foreign_keys=ON; PRAGMA synchronous=FULL");
            if (Scalar(db, "PRAGMA journal_mode=WAL") as string != "wal")
                throw new InvalidOperationException("Could not enable encrypted WAL.");
            long version = (long)Scalar(db, "PRAGMA user_version")!;
            if (version == 0 && !exists)
            {
                using var transaction = db.BeginTransaction();
                Exec(db, transaction, Schema);
                transaction.Commit();
            }
            else if (version != 1) throw new InvalidOperationException("Unsupported cache schema.");
            if (maxPages is int cap && cap > 0)
                _ = Scalar(db, FormattableString.Invariant($"PRAGMA max_page_count={cap}"));
            return new DesktopStore(binding, vault, directory, db, retentionBytes);
        }
        catch { db?.Dispose(); throw; }
        finally { if (key is not null) CryptographicOperations.ZeroMemory(key); }
    }

    private static void CheckCipher(SqliteConnection db)
    {
        if (!AtLeast(Scalar(db, "PRAGMA cipher_version"), new Version(4, 14, 0)) ||
            !AtLeast(Scalar(db, "SELECT sqlite_version()"), new Version(3, 51, 3)))
            throw new InvalidOperationException("SQLCipher 4.14.0 and SQLite 3.51.3 or later required.");
    }

    private static bool AtLeast(object? value, Version floor) => value is string text &&
        Version.TryParse(text.Split(' ', 2)[0], out Version? version) && version >= floor;

    private static object? Scalar(SqliteConnection db, string sql)
    {
        using var command = db.CreateCommand();
        command.CommandText = sql;
        return command.ExecuteScalar();
    }

    private static void Exec(SqliteConnection db, SqliteTransaction? transaction, string sql)
    {
        using var command = db.CreateCommand();
        command.Transaction = transaction;
        command.CommandText = sql;
        command.ExecuteNonQuery();
    }

    // Commit local storage only; delivery and reconciliation are not store responsibilities.
    internal Guid EnqueueText(DesktopCacheBinding requested, string lookup, string bodyJson,
        bool incognito, bool cacheAllowed, long now)
    {
        if (requested != binding || incognito || !cacheAllowed || string.IsNullOrEmpty(lookup) || now < 0)
            throw new InvalidOperationException("Cache policy does not authorize this text row.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        byte[]? key = vault.ReadKey(binding.Slot);
        if (key is null) throw new CryptographicException("Cache key unavailable.");
        int length = key.Length;
        CryptographicOperations.ZeroMemory(key);
        if (length != 32) throw new CryptographicException("Invalid cache key.");

        var id = Guid.NewGuid();
        using var transaction = db.BeginTransaction();
        using var command = db.CreateCommand();
        command.Transaction = transaction;
        command.CommandText = """
            INSERT INTO outbox(message_id,session_lookup,body,created_ms,updated_ms)
            VALUES ($id,$lookup,$body,$now,$now)
            """;
        command.Parameters.AddWithValue("$id", id.ToString());
        command.Parameters.AddWithValue("$lookup", lookup);
        command.Parameters.AddWithValue("$body", bodyJson);
        command.Parameters.AddWithValue("$now", now);
        command.ExecuteNonQuery();
        transaction.Commit();
        return id;
    }

    internal IReadOnlyList<DesktopOutbox.Row> OutboxRows(DesktopCacheBinding requested)
    {
        if (requested != binding) throw new InvalidOperationException("Invalid outbox binding.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        using var cmd = db.CreateCommand();
        cmd.CommandText = """
            SELECT message_id,session_lookup,body,state FROM outbox
            WHERE state!='acknowledged' ORDER BY ordinal
            """;
        using var reader = cmd.ExecuteReader();
        var rows = new List<DesktopOutbox.Row>();
        while (reader.Read())
            rows.Add(new(reader.GetString(0), reader.GetString(1), reader.GetString(2),
                Enum.Parse<DesktopOutbox.State>(reader.GetString(3), ignoreCase: true)));
        return rows;
    }

    internal bool EditQueuedOutbox(DesktopCacheBinding requested, string session, string id, string text, long now)
    {
        text = text.Trim();
        if (text.Length == 0 || Encoding.UTF8.GetByteCount(text) > 16_384) return false;
        using var cmd = OutboxActionCommand(requested, session, id, """
            UPDATE outbox SET body=json_set(body,'$.text',$text),updated_ms=$now
            WHERE session_lookup=$session AND message_id=$id AND state='queued'
            """);
        cmd.Parameters.AddWithValue("$text", text);
        cmd.Parameters.AddWithValue("$now", now);
        return cmd.ExecuteNonQuery() == 1;
    }

    internal bool DismissOutbox(DesktopCacheBinding requested, string session, string id)
    {
        using var cmd = OutboxActionCommand(requested, session, id, """
            DELETE FROM outbox WHERE session_lookup=$session AND message_id=$id
            AND state IN ('queued','ambiguous','failed')
            """);
        return cmd.ExecuteNonQuery() == 1;
    }

    internal string? CopyOutboxDraft(DesktopCacheBinding requested, string session, string id)
    {
        using var cmd = OutboxActionCommand(requested, session, id, """
            SELECT json_extract(body,'$.text') FROM outbox WHERE session_lookup=$session AND message_id=$id
            AND state IN ('ambiguous','failed')
            """);
        return cmd.ExecuteScalar() as string;
    }

    private SqliteCommand OutboxActionCommand(DesktopCacheBinding requested, string session, string id, string sql)
    {
        if (requested != binding) throw new InvalidOperationException("Invalid outbox binding.");
        var cmd = (connection ?? throw new ObjectDisposedException(nameof(DesktopStore))).CreateCommand();
        cmd.CommandText = sql;
        cmd.Parameters.AddWithValue("$session", session);
        cmd.Parameters.AddWithValue("$id", id);
        return cmd;
    }

    internal IReadOnlyList<string> OutboxTrackedSessions(DesktopCacheBinding requested)
    {
        if (requested != binding) throw new InvalidOperationException("Invalid outbox binding.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        using var cmd = db.CreateCommand();
        cmd.CommandText = """
            SELECT DISTINCT session_lookup FROM outbox WHERE body IS NOT NULL AND state!='failed'
            ORDER BY session_lookup
            """;
        using var reader = cmd.ExecuteReader();
        var sessions = new List<string>();
        while (reader.Read()) sessions.Add(reader.GetString(0));
        return sessions;
    }

    internal void ReconcileOutboxTranscript(DesktopCacheBinding requested, string session, IEnumerable<string> ids, long now)
    {
        if (requested != binding) throw new InvalidOperationException("Invalid outbox binding.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        using var tx = db.BeginTransaction();
        using var cmd = db.CreateCommand();
        cmd.Transaction = tx;
        cmd.CommandText = """
            UPDATE outbox SET state='acknowledged',body=NULL,updated_ms=$now
            WHERE session_lookup=$session AND message_id=$id AND body IS NOT NULL
            AND state IN ('sending','ambiguous','acknowledged')
            """;
        cmd.Parameters.AddWithValue("$now", now);
        cmd.Parameters.AddWithValue("$session", session);
        var parameter = cmd.Parameters.Add("$id", SqliteType.Text);
        foreach (var id in ids)
        {
            if (!Guid.TryParseExact(id, "D", out var parsed) || parsed.ToString() != id) continue;
            parameter.Value = id;
            cmd.ExecuteNonQuery();
        }
        Prune(db, tx, now);
        tx.Commit();
    }

    internal bool AdvanceOutbox(DesktopCacheBinding requested, DesktopOutbox.Row row,
        DesktopOutbox.State next, long now, string? receipt = null, string? failure = null)
    {
        if (requested != binding || !DesktopOutbox.Permits(row.State, next))
            throw new InvalidOperationException("Invalid outbox transition.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        using var cmd = db.CreateCommand();
        cmd.CommandText = """
            UPDATE outbox SET state=$next,receipt=$receipt,failure_code=$failure,updated_ms=$now
            WHERE message_id=$id AND state=$previous AND body=$body
            """;
        cmd.Parameters.AddWithValue("$next", next.ToString().ToLowerInvariant());
        cmd.Parameters.AddWithValue("$receipt", (object?)receipt ?? DBNull.Value);
        cmd.Parameters.AddWithValue("$failure", (object?)failure ?? DBNull.Value);
        cmd.Parameters.AddWithValue("$now", now);
        cmd.Parameters.AddWithValue("$id", row.Id);
        cmd.Parameters.AddWithValue("$previous", row.State.ToString().ToLowerInvariant());
        cmd.Parameters.AddWithValue("$body", row.Body);
        return cmd.ExecuteNonQuery() == 1;
    }

    internal string? Snapshot(DesktopCacheBinding requested, DesktopSnapshotKind kind, string lookup,
        bool incognito, bool cacheAllowed, long now, string? displayJson = null)
    {
        if (requested != binding || incognito || (kind == DesktopSnapshotKind.History && (!cacheAllowed || string.IsNullOrEmpty(lookup))))
            throw new InvalidOperationException("Cache policy does not authorize this snapshot.");
        string name = kind switch
        {
            DesktopSnapshotKind.Sessions => "sessions", DesktopSnapshotKind.History => "history",
            DesktopSnapshotKind.Tasks => "tasks", DesktopSnapshotKind.Config => "config",
            DesktopSnapshotKind.ConfigSchema => "configSchema", DesktopSnapshotKind.Agents => "agents",
            _ => throw new ArgumentOutOfRangeException(nameof(kind)),
        };
        if (now < 0) throw new ArgumentOutOfRangeException(nameof(now));
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        using var transaction = db.BeginTransaction();
        if (displayJson is null) Prune(db, transaction, now);
        using var command = db.CreateCommand();
        command.Transaction = transaction;
        command.CommandText = displayJson is null ?
            "UPDATE snapshot SET last_read_ms=$now WHERE kind=$kind AND lookup=$lookup" :
            """
            INSERT INTO snapshot VALUES ($kind,$lookup,$id,$body,$now,$now)
            ON CONFLICT(kind,lookup) DO UPDATE SET body=excluded.body,
                fetched_ms=excluded.fetched_ms,last_read_ms=excluded.last_read_ms
            """;
        command.Parameters.AddWithValue("$kind", name);
        command.Parameters.AddWithValue("$lookup", kind == DesktopSnapshotKind.History ? lookup : "");
        command.Parameters.AddWithValue("$now", now);
        if (displayJson is not null)
        {
            command.Parameters.AddWithValue("$id", Guid.NewGuid().ToString());
            command.Parameters.AddWithValue("$body", displayJson);
        }
        command.ExecuteNonQuery();
        if (displayJson is not null) Prune(db, transaction, now);
        transaction.Commit();
        PruneDisk(db);
        if (displayJson is not null) return null;
        command.Transaction = null;
        command.CommandText = "SELECT body FROM snapshot WHERE kind=$kind AND lookup=$lookup";
        return command.ExecuteScalar() as string;
    }

    internal T PendingEditTransaction<T>(DesktopCacheBinding requested, Func<SqliteConnection, SqliteTransaction, T> action)
    {
        if (requested != binding) throw new InvalidOperationException("Cache binding mismatch.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        var key = vault.ReadKey(binding.Slot) ?? throw new CryptographicException("Cache key unavailable.");
        int length = key.Length;
        CryptographicOperations.ZeroMemory(key);
        if (length != 32) throw new CryptographicException("Invalid cache key.");
        using var transaction = db.BeginTransaction();
        var result = action(db, transaction);
        transaction.Commit();
        return result;
    }

    internal void RemoveHistory(DesktopCacheBinding requested, string session)
    {
        if (requested != binding || string.IsNullOrEmpty(session)) throw new InvalidOperationException("Invalid history binding.");
        var db = connection ?? throw new ObjectDisposedException(nameof(DesktopStore));
        using var command = db.CreateCommand();
        command.CommandText = "DELETE FROM snapshot WHERE kind='history' AND lookup=$session";
        command.Parameters.AddWithValue("$session", session);
        command.ExecuteNonQuery();
    }

    private void PruneDisk(SqliteConnection db)
    {
        bool OverBudget()
        {
            long bytes = 0;
            foreach (string name in new[] { "cache.db", "cache.db-wal", "cache.db-shm" })
            {
                try { bytes += new FileInfo(Path.Combine(directory, name)).Length; }
                catch (FileNotFoundException) when (name != "cache.db") { }
            }
            return bytes > retentionBytes;
        }
        if (!OverBudget()) return;
        using var command = db.CreateCommand();
        void Checkpoint()
        {
            command.CommandText = "PRAGMA wal_checkpoint(TRUNCATE)";
            if (Convert.ToInt64(command.ExecuteScalar(), CultureInfo.InvariantCulture) != 0)
                throw new IOException("Could not checkpoint desktop cache.");
        }
        Checkpoint();
        while (OverBudget())
        {
            command.CommandText = "VACUUM";
            command.ExecuteNonQuery();
            Checkpoint();
            if (!OverBudget()) return;
            command.CommandText = "DELETE FROM snapshot WHERE row_id=(SELECT row_id FROM snapshot ORDER BY last_read_ms, row_id LIMIT 1)";
            if (command.ExecuteNonQuery() == 0) return;
        }
    }

    private static void Prune(SqliteConnection db, SqliteTransaction transaction, long now)
    {
        using var command = db.CreateCommand();
        command.Transaction = transaction;
        command.CommandText = """
            DELETE FROM snapshot WHERE last_read_ms <= $age;
            DELETE FROM outbox WHERE state='acknowledged' AND body IS NULL AND updated_ms <= $receipt;
            """;
        command.Parameters.AddWithValue("$age", now - 2592000000L);
        command.Parameters.AddWithValue("$receipt", now - 604800000L);
        command.ExecuteNonQuery();
    }

    internal void Purge(DesktopCachePurge reason)
    {
        Dispose();
        PurgeDirectory(directory, binding, vault);
    }

    internal static void Purge(string root, DesktopCacheBinding binding, IDesktopCacheVault vault,
        DesktopCachePurge reason) => PurgeDirectory(Path.Combine(root, binding.Slot), binding, vault);

    private static void PurgeDirectory(string directory, DesktopCacheBinding binding, IDesktopCacheVault vault)
    {
        if (Directory.Exists(directory))
        {
            LocalFiles.RefuseReparsePoint(directory);
            Directory.Delete(directory, recursive: true);
        }
        vault.DeleteKey(binding.Slot);
    }

    public void Dispose()
    {
        connection?.Dispose();
        connection = null;
    }

    private const string Schema = """
        CREATE TABLE snapshot (
            kind TEXT NOT NULL CHECK(kind IN ('sessions','history','tasks','config','configSchema','agents')),
            lookup TEXT NOT NULL, row_id TEXT NOT NULL PRIMARY KEY, body TEXT NOT NULL CHECK(json_valid(body)),
            fetched_ms INTEGER NOT NULL, last_read_ms INTEGER NOT NULL, UNIQUE(kind,lookup),
            CHECK(COALESCE(json_type(body,'$.source') IS NOT NULL AND json_type(body,'$.projection') IS NOT NULL
              AND CASE kind
                WHEN 'history' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=500
                WHEN 'sessions' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=100
                WHEN 'tasks' THEN json_type(body,'$.projection')='array' AND json_array_length(body,'$.projection')<=500
                ELSE 1 END,0)));
        CREATE TABLE outbox (
            ordinal INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT NOT NULL UNIQUE, session_lookup TEXT NOT NULL,
            body TEXT CHECK(body IS NULL OR json_valid(body)),
            state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','sending','acknowledged','failed','ambiguous')),
            created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, receipt TEXT, failure_code TEXT,
            CHECK(body IS NULL AND state='acknowledged' OR COALESCE(
                json_type(body,'$.text')='text' AND length(CAST(json_extract(body,'$.text') AS BLOB))
                BETWEEN 1 AND 16384,0)));
        CREATE TRIGGER unresolved_outbox_limit BEFORE INSERT ON outbox
            WHEN NEW.state!='acknowledged' AND (SELECT count(*) FROM outbox WHERE state!='acknowledged')>=100
            BEGIN SELECT raise(ABORT, 'outbox capacity reached'); END;
        CREATE TABLE pending_edit (
            row_id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('config','task')),
            target_lookup TEXT NOT NULL, body TEXT NOT NULL CHECK(json_valid(body)),
            state TEXT NOT NULL DEFAULT 'draft' CHECK(state IN ('draft','submitting','applied','conflict','failed')),
            created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, failure_code TEXT, UNIQUE(kind,target_lookup));
        CREATE TABLE local_pref (key TEXT NOT NULL PRIMARY KEY, value TEXT NOT NULL);
        PRAGMA user_version=1;
        """;
}
