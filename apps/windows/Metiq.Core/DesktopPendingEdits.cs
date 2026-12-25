using System.Text;
using System.Text.Json;
using Microsoft.Data.Sqlite;

namespace Metiq;

// Call only on the per-binding storage writer. The RPC delegate must use the
// original authenticated connection, not look up the active profile on each call.
internal sealed class DesktopPendingEdits(DesktopStore store, DesktopCacheBinding binding)
{
    internal readonly record struct Target(string? TaskId)
    {
        internal static Target Config => new(null);
        internal string Kind => TaskId is null ? "config" : "task";
        internal string Lookup => TaskId ?? "config";
        internal string BaseKey => TaskId is null ? "baseHash" : "expected_revision";
        internal string Resource => TaskId is null ? "config" : $"task:{TaskId}";
    }
    internal sealed record Edit(string Id, Target Target, JsonElement Body, string State, string? FailureCode);
    internal sealed record Outcome(string State, bool RestartPending = false);
    internal delegate JsonElement Rpc(string method, object parameters);

    private static readonly object Empty = new { };
    private static Edit Decode(SqliteDataReader row) => new(row.GetString(0),
        new(row.GetString(1) == "config" ? null : row.GetString(2)),
        JsonSerializer.Deserialize<JsonElement>(row.GetString(3)), row.GetString(4), row.IsDBNull(5) ? null : row.GetString(5));

    private static SqliteCommand Command(SqliteConnection db, SqliteTransaction tx, string sql,
        params (string Key, object? Value)[] args)
    {
        var cmd = db.CreateCommand();
        cmd.Transaction = tx;
        cmd.CommandText = sql;
        foreach (var (key, value) in args) cmd.Parameters.AddWithValue(key, value ?? DBNull.Value);
        return cmd;
    }

    private const string Projection = "SELECT row_id,kind,target_lookup,body,state,failure_code FROM pending_edit";
    private static Edit? Read(SqliteConnection db, SqliteTransaction tx, Target target)
    {
        using var cmd = Command(db, tx, Projection + " WHERE kind=$kind AND target_lookup=$lookup",
            ("$kind", target.Kind), ("$lookup", target.Lookup));
        using var row = cmd.ExecuteReader();
        return row.Read() ? Decode(row) : null;
    }

    internal IReadOnlyList<Edit> List() => store.PendingEditTransaction<IReadOnlyList<Edit>>(binding, (db, tx) =>
    {
        using var cmd = Command(db, tx, Projection + " ORDER BY created_ms,row_id");
        using var rows = cmd.ExecuteReader();
        var result = new List<Edit>();
        while (rows.Read()) result.Add(Decode(rows));
        return result.AsReadOnly();
    });

    internal Edit Save(Target target, JsonElement @base, JsonElement originals, JsonElement changes, long now,
        JsonElement schema = default)
    {
        ArgumentOutOfRangeException.ThrowIfNegative(now);
        var originalValues = Object(originals);
        var additions = Object(changes);
        if (additions.Count == 0) throw InvalidEdit();
        if (target.TaskId is null)
        {
            if (@base.ValueKind != JsonValueKind.String || @base.GetString() is not { Length: 64 } hash ||
                hash.Any(c => c is not (>= '0' and <= '9' or >= 'a' and <= 'f')) || InvalidFields(additions, schema).Length != 0 ||
                additions.Keys.Any(key => !originalValues.TryGetValue(key, out var value) || !SafeValue(value))) throw InvalidEdit();
        }
        else
        {
            if (target.TaskId.Length == 0 || target.TaskId.Trim() != target.TaskId || Bytes(target.TaskId) > 256 ||
                @base.ValueKind != JsonValueKind.Number || !@base.TryGetInt64(out long rev) || rev is < 1 or > 9007199254740991L)
                throw InvalidEdit();
            foreach (var key in additions.Keys.ToArray())
            {
                additions[key] = TaskValue(key, additions[key]);
                if (originalValues.TryGetValue(key, out var value) && !SafeValue(value)) throw InvalidEdit();
            }
        }
        return store.PendingEditTransaction(binding, (db, tx) =>
        {
            var previous = Read(db, tx, target);
            if (previous?.State == "applied")
            {
                using var delete = Command(db, tx, "DELETE FROM pending_edit WHERE row_id=$id", ("$id", previous.Id));
                delete.ExecuteNonQuery();
                previous = null;
            }
            if (previous is not null && (previous.State != "draft" || !JsonElement.DeepEquals(previous.Body.At(target.BaseKey), @base)))
                throw StaleDraft();
            var merged = previous is null ? new Dictionary<string, JsonElement>(StringComparer.Ordinal) : Assignments(previous);
            var first = previous is null ? new Dictionary<string, JsonElement>(StringComparer.Ordinal) : Object(previous.Body.At("originals"));
            foreach (var (key, value) in additions)
            {
                if (!merged.ContainsKey(key)) first[key] = originalValues.GetValueOrDefault(key, JsonSerializer.SerializeToElement<object?>(null));
                merged[key] = value;
            }
            if (target.TaskId is null && (merged.Count > 32 || InvalidFields(merged, schema).Length != 0)) throw InvalidEdit();
            var body = new Dictionary<string, object?>
            {
                [target.BaseKey] = @base, ["originals"] = first, ["changes"] = WireChanges(target, merged)
            };
            if (target.TaskId is not null) body["task_id"] = target.TaskId;
            var id = previous?.Id ?? Guid.NewGuid().ToString();
            var encoded = JsonSerializer.SerializeToElement(body);
            if (target.TaskId is not null && Bytes(encoded.GetRawText()) > 64 * 1024) throw InvalidEdit();
            using var cmd = Command(db, tx, """
                INSERT INTO pending_edit(row_id,kind,target_lookup,body,created_ms,updated_ms) VALUES ($id,$kind,$lookup,$body,$now,$now)
                ON CONFLICT(kind,target_lookup) DO UPDATE SET body=excluded.body,updated_ms=excluded.updated_ms
                """, ("$id", id), ("$kind", target.Kind), ("$lookup", target.Lookup), ("$body", encoded.GetRawText()), ("$now", now));
            cmd.ExecuteNonQuery();
            return new Edit(id, target, encoded, "draft", null);
        });
    }

    internal static (JsonElement Base, JsonElement Current) Current(Target target, Rpc rpc)
    {
        var result = target.TaskId is null ? rpc("config.desktopGet", Empty) : rpc("tasks.get", new { task_id = target.TaskId }).At("task");
        if (target.TaskId is not null && result.String("task_id") != target.TaskId) throw new GatewayException("protocol");
        return target.TaskId is null ? (result.GetProperty("baseHash"), result.GetProperty("values")) : (result.GetProperty("revision"), result);
    }

    internal IReadOnlyList<Edit> ReviewOnConnect(long now, Rpc rpc)
    {
        foreach (var row in List())
        {
            try
            {
                if (row.State == "submitting") Reconcile(row.Target, now, rpc);
                else if (row.State == "draft")
                {
                    if (row.Target.TaskId is null && InvalidFields(Assignments(row), rpc("config.desktopSchema", Empty)) is { Length: > 0 } invalid)
                    {
                        store.PendingEditTransaction(binding, (db, tx) => {
                            Transition(db, tx, row, "draft", "failed", now, "schema_changed", SchemaFailureBody(row, invalid));
                            return true;
                        });
                        continue;
                    }
                    if (!JsonElement.DeepEquals(row.Body.At(row.Target.BaseKey), Current(row.Target, rpc).Base))
                        store.PendingEditTransaction(binding, (db, tx) => {
                            Transition(db, tx, row, "draft", "conflict", now);
                            return true;
                        });
                }
            }
            catch (GatewayException) { /* Preserve unreviewable drafts without submitting. */ }
        }
        return List().Where(row => row.State != "applied").ToArray();
    }

    internal void Revise(Edit reviewed, HashSet<string> keep, long now, JsonElement freshBase = default, JsonElement current = default) =>
        store.PendingEditTransaction(binding, (db, tx) =>
        {
            var row = Read(db, tx, reviewed.Target);
            if (row is null || row.Id != reviewed.Id || row.State != reviewed.State || row.State == "submitting" ||
                !JsonElement.DeepEquals(row.Body, reviewed.Body)) throw StaleDraft();
            var changes = Assignments(row).Where(pair => keep.Contains(pair.Key)).ToDictionary();
            if (changes.Count == 0)
            {
                using var delete = Command(db, tx, "DELETE FROM pending_edit WHERE row_id=$id", ("$id", row.Id));
                delete.ExecuteNonQuery();
            }
            else
            {
                var body = Object(row.Body).ToDictionary(pair => pair.Key, pair => (object)pair.Value);
                body["changes"] = WireChanges(row.Target, changes);
                var originals = Object(freshBase.ValueKind == JsonValueKind.Undefined ? row.Body.At("originals") : current);
                body["originals"] = originals.Where(pair => changes.ContainsKey(pair.Key)).ToDictionary();
                var rebase = freshBase.ValueKind != JsonValueKind.Undefined;
                if (rebase) { body[row.Target.BaseKey] = freshBase; body.Remove("invalid_fields"); }
                Transition(db, tx, row, row.State, rebase ? "draft" : row.State, now, rebase ? null : row.FailureCode, JsonSerializer.Serialize(body));
            }
            return true;
        });

    internal void Discard(string id) => store.PendingEditTransaction(binding, (db, tx) =>
    {
        using var cmd = Command(db, tx, "DELETE FROM pending_edit WHERE row_id=$id AND state!='submitting'", ("$id", id));
        return cmd.ExecuteNonQuery() == 1 ? true : throw StaleDraft();
    });

    internal Outcome Submit(Edit reviewed, long now, Rpc rpc)
    {
        ArgumentOutOfRangeException.ThrowIfNegative(now);
        var target = reviewed.Target;
        var edit = store.PendingEditTransaction(binding, (db, tx) =>
        {
            var row = Read(db, tx, target);
            if (row is null || row.State != "draft" || row.Id != reviewed.Id || !JsonElement.DeepEquals(row.Body, reviewed.Body))
                throw StaleDraft();
            Transition(db, tx, row, "draft", "submitting", now);
            return row;
        });
        var changes = Assignments(edit);
        if (target.TaskId is null)
        {
            string[] invalid;
            try { invalid = InvalidFields(changes, rpc("config.desktopSchema", Empty)); }
            catch { Finish(edit, "draft", now); throw; } // No mutation sent.
            if (invalid.Length != 0) return SchemaFailed(edit, invalid, now);
        }

        var parameters = Object(edit.Body);
        parameters.Remove("originals");
        if (target.TaskId is null) parameters["restart"] = JsonSerializer.SerializeToElement("defer");
        JsonElement reply;
        try { reply = rpc(target.TaskId is null ? "config.desktopPatch" : "tasks.update", parameters); }
        catch (GatewayException e) when (e.RemoteDetails.HasValue)
        {
            // On a definitive rejection, check for a schema race before classifying conflict.
            if (target.TaskId is null)
            {
                string[] invalid = [];
                try { invalid = InvalidFields(changes, rpc("config.desktopSchema", Empty)); }
                catch (Exception readError) when (readError is GatewayException or IOException or OperationCanceledException or System.Net.WebSockets.WebSocketException) { }
                if (invalid.Length != 0) return SchemaFailed(edit, invalid, now);
            }
            return e.Code == "INVALID_REQUEST" && e.RemoteDetails.Value.String("resource") == target.Resource
                ? Finish(edit, "conflict", now) : Finish(edit, "failed", now, "rejected");
        }
        catch (Exception e) when (e is GatewayException or IOException or OperationCanceledException or System.Net.WebSockets.WebSocketException)
        {
            return new("submitting"); // Not proof of non-delivery. Read after reconnect.
        }
        if (target.TaskId is null)
        {
            var restart = reply.At("restart_pending").ValueKind;
            if (reply.At("ok").ValueKind != JsonValueKind.True || reply.String("hash") is null ||
                restart is not (JsonValueKind.True or JsonValueKind.False)) return new("submitting");
            return Finish(edit, "applied", now) with { RestartPending = restart == JsonValueKind.True };
        }
        var task = reply.At("task");
        return task.String("task_id") == target.TaskId && task.At("revision").ValueKind == JsonValueKind.Number
            ? Finish(edit, "applied", now) : new("submitting");
    }

    internal Outcome Reconcile(Target target, long now, Rpc rpc)
    {
        ArgumentOutOfRangeException.ThrowIfNegative(now);
        var edit = store.PendingEditTransaction(binding, (db, tx) => Read(db, tx, target)) ?? throw StaleDraft();
        if (edit.State != "submitting") return new(edit.State);
        var values = target.TaskId is null
            ? rpc("config.desktopGet", Empty).At("values")
            : rpc("tasks.get", new { task_id = target.TaskId }).At("task");
        if (values.ValueKind != JsonValueKind.Object || (target.TaskId is not null && values.String("task_id") != target.TaskId))
            throw new GatewayException("protocol");
        bool matches = Assignments(edit).All(pair =>
        {
            var current = values.At(pair.Key);
            if (current.ValueKind != JsonValueKind.Undefined) return JsonElement.DeepEquals(current, pair.Value);
            return target.TaskId is not null && pair.Key == "dependencies" && pair.Value.GetArrayLength() == 0;
        });
        return Finish(edit, matches ? "applied" : "conflict", now);
    }

    private Outcome SchemaFailed(Edit edit, string[] invalid, long now) =>
        Finish(edit, "failed", now, "schema_changed", SchemaFailureBody(edit, invalid));

    private static string SchemaFailureBody(Edit edit, string[] invalid)
    {
        var original = Object(edit.Body.At("originals"));
        var changes = Assignments(edit);
        foreach (var field in invalid) { original.Remove(field); changes.Remove(field); }
        return JsonSerializer.Serialize(new { baseHash = edit.Body.At("baseHash"), originals = original,
            changes = WireChanges(edit.Target, changes), invalid_fields = invalid });
    }

    private Outcome Finish(Edit edit, string state, long now, string? code = null, string? body = null) =>
        store.PendingEditTransaction(binding, (db, tx) =>
        {
            Transition(db, tx, edit, "submitting", state, now, code, body);
            return new Outcome(state);
        });

    private static void Transition(SqliteConnection db, SqliteTransaction tx, Edit edit, string from, string state,
        long now, string? code = null, string? body = null)
    {
        using var cmd = Command(db, tx, """
            UPDATE pending_edit SET state=$state,failure_code=$code,body=COALESCE($body,body),updated_ms=$now
            WHERE row_id=$id AND state=$from
            """, ("$state", state), ("$code", code), ("$body", body), ("$now", now), ("$id", edit.Id), ("$from", from));
        if (cmd.ExecuteNonQuery() != 1) throw StaleDraft();
    }

    private static Dictionary<string, JsonElement> Object(JsonElement obj) => obj.ValueKind == JsonValueKind.Object
        ? obj.EnumerateObject().ToDictionary(prop => prop.Name, prop => prop.Value, StringComparer.Ordinal) : throw InvalidEdit();
    internal static Dictionary<string, JsonElement> Assignments(Edit edit) => edit.Target.TaskId is null
        ? edit.Body.At("changes").EnumerateArray().ToDictionary(item => item.String("path")!, item => item.At("value"), StringComparer.Ordinal)
        : Object(edit.Body.At("changes"));
    private static object WireChanges(Target target, Dictionary<string, JsonElement> changes) => target.TaskId is null
        ? changes.OrderBy(pair => pair.Key, StringComparer.Ordinal).Select(pair => new { path = pair.Key, value = pair.Value }).ToArray() : changes;

    private static string[] InvalidFields(Dictionary<string, JsonElement> changes, JsonElement schema)
    {
        var version = schema.At("schemaVersion");
        var fields = schema.At("fields");
        if (version.ValueKind != JsonValueKind.Number || !version.TryGetInt32(out int v) || v != 1 || fields.ValueKind != JsonValueKind.Array)
            throw new GatewayException("protocol");
        return changes.Where(pair =>
        {
            var entries = fields.EnumerateArray().Where(field => field.String("path") == pair.Key).Take(2).ToArray();
            return entries.Length != 1 || !Allowed(entries[0], pair.Value);
        }).Select(pair => pair.Key).Order(StringComparer.Ordinal).ToArray();
    }

    private static bool Allowed(JsonElement field, JsonElement value) =>
        field.At("editable").ValueKind == JsonValueKind.True && field.At("sensitive").ValueKind == JsonValueKind.False && SafeValue(value) &&
        (value.ValueKind == JsonValueKind.Null ? field.At("nullable").ValueKind == JsonValueKind.True : field.String("type") switch
        {
            "bool" => value.ValueKind is JsonValueKind.True or JsonValueKind.False,
            "string" => value.ValueKind == JsonValueKind.String,
            "enum" => value.ValueKind == JsonValueKind.String && field.At("enum").Strings().Contains(value.GetString()),
            "integer" => value.ValueKind == JsonValueKind.Number && value.TryGetInt64(out _),
            "number" => value.ValueKind == JsonValueKind.Number,
            "stringList" => value.ValueKind == JsonValueKind.Array,
            _ => false,
        });

    private static bool SafeValue(JsonElement value) => value.ValueKind switch
    {
        JsonValueKind.Undefined or JsonValueKind.Object => false,
        JsonValueKind.String => !value.GetString()!.Contains("[REDACTED]", StringComparison.Ordinal),
        JsonValueKind.Array => value.EnumerateArray().All(item => item.ValueKind == JsonValueKind.String && SafeValue(item)),
        _ => true,
    };

    private static JsonElement TaskValue(string field, JsonElement value)
    {
        if (field == "dependencies" && value.ValueKind == JsonValueKind.Array)
        {
            var ids = value.EnumerateArray().Select(item => item.ValueKind == JsonValueKind.String ? item.GetString()!.Trim() : "").ToArray();
            if (ids.Length <= 64 && ids.Distinct(StringComparer.Ordinal).Count() == ids.Length && ids.All(id => Bytes(id) is > 0 and <= 256))
                return JsonSerializer.SerializeToElement(ids);
        }
        if (value.ValueKind == JsonValueKind.String)
        {
            string text = value.GetString()!;
            switch (field)
            {
                case "title" when Bytes(text.Trim()) is > 0 and <= 512: return JsonSerializer.SerializeToElement(text.Trim());
                case "instructions" when !string.IsNullOrWhiteSpace(text) && Bytes(text) <= 16384: return value;
                case "priority" when text is "low" or "medium" or "high": return value;
                case "assigned_agent" when Bytes(text.Trim().ToLowerInvariant()) is > 0 and <= 64:
                    return JsonSerializer.SerializeToElement(text.Trim().ToLowerInvariant());
            }
        }
        throw InvalidEdit();
    }

    private static int Bytes(string text) => Encoding.UTF8.GetByteCount(text);
    private static ArgumentException InvalidEdit() => new("Invalid or disallowed pending edit fields.");
    private static InvalidOperationException StaleDraft() => new("Pending edit must be reviewed again.");
}
