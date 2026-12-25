using System.Text.Json;

namespace Metiq;

internal sealed class HistoryProjection
{
    internal JsonElement Latest { get; private set; }
    internal JsonElement[] Older { get; private set; } = [];
    internal string? Before { get; private set; }
    internal string? Cursor => Latest.String("deltaCursor");
    internal JsonElement Revision => Latest.At("stateRevision");
    internal static JsonElement[] Messages(JsonElement value) =>
        (value.At("messages").ValueKind == JsonValueKind.Array ? value.At("messages") : value.At("entries")) is
            { ValueKind: JsonValueKind.Array } rows ? rows.EnumerateArray().ToArray() : [];

    internal bool Apply(string session, JsonElement reply, string? requestedCursor, JsonElement requestedRevision)
    {
        if (!Valid(session, reply)) return false;
        bool delta = reply.String("kind") == "delta";
        if (delta && (requestedCursor is null || requestedCursor != Cursor || !requestedRevision.Equals(Revision))) return false;
        var fields = delta ? Fields(Latest) : new Dictionary<string, JsonElement>();
        foreach (var property in reply.EnumerateObject()) fields[property.Name] = property.Value;
        var messages = delta ? Messages(Latest).Concat(Messages(reply)) : Messages(reply).AsEnumerable();
        var seen = new HashSet<string>(StringComparer.Ordinal);
        var distinct = messages.Where(row => row.String("entry_id") is not { } id || seen.Add(id)).TakeLast(501).ToArray();
        fields["messages"] = JsonSerializer.SerializeToElement(distinct.TakeLast(500));
        fields.Remove("entries");
        if (!delta) { Older = []; Before = reply.String("olderCursor"); }
        if (distinct.Length > 500) { Older = []; Before = null; }
        Latest = JsonSerializer.SerializeToElement(fields);
        return true;
    }

    internal bool Prepend(string session, JsonElement reply, string requestedBefore)
    {
        if (requestedBefore != Before || reply.String("kind") != "full" || !Valid(session, reply)) return false;
        Older = Messages(reply).Concat(Older).TakeLast(500).ToArray();
        Before = Older.Length < 500 ? reply.String("olderCursor") : null;
        return true;
    }

    internal JsonElement Display()
    {
        if (Older.Length == 0) return Latest;
        var fields = Fields(Latest);
        fields["messages"] = JsonSerializer.SerializeToElement(Older.Concat(Messages(Latest)));
        return JsonSerializer.SerializeToElement(fields);
    }

    private static bool Valid(string session, JsonElement reply) => reply.ValueKind == JsonValueKind.Object &&
        (reply.String("sessionKey") ?? reply.String("session_id") ?? session) == session &&
        (reply.String("kind") is null ? reply.At("entries").ValueKind == JsonValueKind.Array :
            reply.String("kind") is "full" or "delta" && reply.At("messages").ValueKind == JsonValueKind.Array &&
            !string.IsNullOrWhiteSpace(reply.String("deltaCursor")));
    private static Dictionary<string, JsonElement> Fields(JsonElement obj) =>
        obj.EnumerateObject().ToDictionary(p => p.Name, p => p.Value);
}

internal sealed class SnapshotRead
{
    internal bool Pending { get; private set; }
    private bool dirty;
    internal async Task RefreshAsync(Func<Task> read)
    {
        if (Pending) { dirty = true; return; }
        Pending = true;
        try
        {
            do { dirty = false; await read(); } while (dirty);
        }
        finally { Pending = false; }
    }
}

public sealed partial class DaemonContext
{
    private sealed class HistoryQuery
    {
        internal HistoryProjection Value = new();
        internal readonly SnapshotRead Read = new();
        internal JsonElement Saved;
        internal bool Paging, Dirty;
    }
    private readonly Dictionary<string, HistoryQuery> histories = new(StringComparer.Ordinal);
    private SnapshotRead sessionRead = new();
    private JsonElement savedSessions;
    private string? savedDevice;
    private CancellationToken snapshotToken;
    private bool sessionsSaved;
    public bool SessionsSaved => Storage?.Enabled == true && sessionsSaved &&
        (Status != "ready" || Connection?.Allows("sessions.list") == true);

    internal JsonElement HistoryFor(string session) => histories.TryGetValue(session, out var query)
        ? query.Value.Latest.ValueKind == JsonValueKind.Object ? query.Value.Display() : HistorySaved(session) ? query.Saved : default : default;
    internal bool HistorySaved(string session) => SavedSession(session) && histories.TryGetValue(session, out var query) &&
        query.Value.Latest.ValueKind == JsonValueKind.Undefined && query.Saved.ValueKind == JsonValueKind.Object &&
        (Status != "ready" || Connection?.Allows("chat.history") == true);
    internal bool HasOlder(string session) => histories.TryGetValue(session, out var query) && query.Value.Before is not null;

    private static bool CacheFailure(Exception e) => e is IOException or InvalidOperationException or UnauthorizedAccessException or
        Microsoft.Data.Sqlite.SqliteException or System.Security.Cryptography.CryptographicException or JsonException;

    private async Task RestoreSnapshotsAsync()
    {
        if (Storage is null) return;
        try
        {
            var saved = await Storage.ReadSavedAsync();
            savedDevice = lastDurableDevice = saved.Device;
            if (saved.Sessions.String("source") == "" && saved.Sessions.At("projection") is { ValueKind: JsonValueKind.Array } rows)
                savedSessions = Sessions = JsonSerializer.SerializeToElement(new { sessions = rows });
            sessionsSaved = Sessions.ValueKind == JsonValueKind.Object;
            outboxRows = saved.Rows;
            Changed?.Invoke();
        }
        catch (Exception e) when (CacheFailure(e)) { /* The live connection can still proceed. */ }
    }

    private async Task SaveAsync(IOperatorConnection owner, DesktopSnapshotKind kind, string session, JsonElement projection)
    {
        if (Storage?.Enabled != true || owner != Connection || owner.PairedDeviceId is not { } device) return;
        try { await Storage.SaveProjectionAsync(device, kind, session, projection, snapshotToken); }
        catch (Exception e) when (CacheFailure(e) || e is OperationCanceledException) { }
    }

    private Task RefreshSessionsAsync(IOperatorConnection owner) => sessionRead.RefreshAsync(async () =>
    {
        if (Status != "ready" || owner != Connection || !owner.Allows("sessions.list")) return;
        try
        {
            var reply = await owner.CallAsync("sessions.list", new { limit = 100 }, snapshotToken);
            if (owner != Connection || !Gateway.Valid("SessionsListResult", reply)) return;
            var rows = reply.At("sessions").EnumerateArray().Where(row => row.String("cachePolicy") == "allowed")
                .Take(100).Select(row => new { key = row.String("key"), agentId = row.String("agentId"), cachePolicy = "allowed" });
            var safe = JsonSerializer.SerializeToElement(new { sessions = rows });
            await SaveAsync(owner, DesktopSnapshotKind.Sessions, "", safe.At("sessions"));
            if (owner != Connection) return;
            if (Storage?.Enabled == true && owner.PairedDeviceId is { } device) { savedDevice = device; savedSessions = safe; }
            Sessions = reply;
            sessionsSaved = false;
            sessionsReconciled = true;
            await DrainOutboxAsync(owner, reconcile: true);
        }
        catch (Exception e) when (e is GatewayException or OperationCanceledException) { }
        finally
        {
            if (owner == Connection)
            {
                entrySessionReadOwner = owner;
                Changed?.Invoke();
            }
        }
    });

    private bool SavedSession(string session) => Storage?.Enabled == true && savedSessions.At("sessions") is
        { ValueKind: JsonValueKind.Array } rows && rows.EnumerateArray().Any(row => row.String("key") == session);

    internal Task RefreshHistoryAsync(string session) => RefreshHistoryAsync(session, invalidate: false);
    private Task RefreshHistoryAsync(string session, bool invalidate)
    {
        if (!histories.TryGetValue(session, out var query)) histories.Add(session, query = new());
        if (query.Paging) { query.Dirty |= invalidate; return Task.CompletedTask; }
        if (!invalidate && query.Read.Pending) return Task.CompletedTask;
        return query.Read.RefreshAsync(async () =>
        {
            var generation = Generation;
            var owner = Status == "ready" ? Connection : null;
            bool Current() => generation == Generation && histories.GetValueOrDefault(session) == query;
            if (query.Saved.ValueKind == JsonValueKind.Undefined && query.Value.Latest.ValueKind == JsonValueKind.Undefined &&
                SavedSession(session) && savedDevice is { } device && (owner is null || owner.PairedDeviceId == device))
            {
                try
                {
                    var saved = await Storage!.ReadSavedHistoryAsync(device, session);
                    if (!Current()) return;
                    if (saved.String("source") == session && saved.At("projection") is { ValueKind: JsonValueKind.Array } projection)
                        query.Saved = JsonSerializer.SerializeToElement(new { cachePolicy = "allowed", messages = projection });
                    Changed?.Invoke();
                }
                catch (Exception e) when (CacheFailure(e)) { }
            }
            if (!Current() || owner is null || !owner.Allows("chat.history")) return;
            try
            {
                var cursor = owner.HistoryDelta ? query.Value.Cursor : null;
                var revision = query.Value.Revision;
                var args = new Dictionary<string, object> { ["sessionKey"] = session, ["limit"] = 100 };
                if (cursor is not null)
                {
                    args["cursor"] = cursor;
                    if (revision.ValueKind == JsonValueKind.Object) args["knownState"] = revision;
                }
                var reply = await owner.CallAsync("chat.history", args, snapshotToken);
                if (!Current()) return;
                if (!query.Value.Apply(session, reply, cursor, revision))
                {
                    var full = await owner.CallAsync("chat.history", new { sessionKey = session, limit = 100 }, snapshotToken);
                    if (!Current() || !query.Value.Apply(session, full, null, default)) return;
                }
                var latest = query.Value.Latest;
                var policy = latest.String("cachePolicy");
                var safe = policy == "allowed" ? JsonSerializer.SerializeToElement(new
                {
                    cachePolicy = policy,
                    messages = HistoryProjection.Messages(latest).Where(row => row.String("role") is "user" or "assistant")
                        .TakeLast(500).Select(row => new { role = row.String("role"), text = row.String("text") })
                }) : default;
                await SaveAsync(owner, DesktopSnapshotKind.History, session, safe.At("messages"));
                if (!Current()) return;
                query.Saved = safe;
                Changed?.Invoke();
            }
            catch (GatewayException e) when (e.IsPermissionDenial || e.Code is "NOT_FOUND" or "FORBIDDEN" or "UNAUTHORIZED")
            {
                if (!Current()) return;
                query.Value = new(); query.Saved = default;
                await SaveAsync(owner, DesktopSnapshotKind.History, session, default);
                if (Current()) Changed?.Invoke();
            }
            catch (Exception e) when (e is GatewayException or OperationCanceledException) { }
        });
    }

    internal async Task LoadOlderAsync(string session)
    {
        if (Status != "ready" || Connection is not { } owner || !owner.Allows("chat.history") ||
            !histories.TryGetValue(session, out var query) || query.Read.Pending || query.Paging || query.Value.Before is not { } before) return;
        query.Paging = true;
        try
        {
            var reply = await owner.CallAsync("chat.history", new { sessionKey = session, beforeCursor = before, limit = 100 }, snapshotToken);
            if (Connection != owner) return;
            if (!query.Value.Prepend(session, reply, before)) { query.Value = new(); query.Dirty = true; }
            Changed?.Invoke();
        }
        catch (GatewayException)
        {
            if (Connection == owner) { query.Value = new(); query.Dirty = true; }
        }
        catch (OperationCanceledException) { }
        finally { query.Paging = false; }
        if (query.Dirty && Connection == owner) { query.Dirty = false; await RefreshHistoryAsync(session, invalidate: true); }
    }

    private void ResetSnapshots(bool keepSaved)
    {
        sessionsReconciled = false;
        if (!keepSaved) { savedDevice = null; savedSessions = default; histories.Clear(); }
        else foreach (var session in histories.Keys.ToArray()) histories[session] = new() { Saved = histories[session].Saved };
        sessionRead = new();
        Sessions = savedSessions;
        sessionsSaved = Sessions.ValueKind == JsonValueKind.Object;
    }
}
