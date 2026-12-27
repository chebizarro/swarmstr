using System.Text.Json;
using Metiq.App.Gateway;
using static Metiq.App.Gateway.DesktopContract.Method;

namespace Metiq;

internal static class MemoryBrowser
{
    internal static readonly string[] Controls = [Method_memory_list, Method_memory_search, Method_memory_status,
        Method_memory_put, Method_memory_record_forget, Method_memory_intents_arm, Method_memory_intents_cancel];
    internal static readonly string[] Scopes = ["agent", "user", "project", "local", "session", "team"];
    internal static readonly string[] Types = ["fact", "preference", "decision", "constraint", "episode", "tool_lesson",
        "summary", "artifact_ref", "feedback", "reference"];

    internal static bool Allows(IOperatorConnection? peer, string method) =>
        (Controls.Contains(method) || method is Method_memory_get or Method_memory_graph_get or Method_memory_graph_link_evidence
            or Method_memory_link_put or Method_memory_link_remove or Method_sessions_list) &&
        peer?.ManagementGrant is { Role: "operator" } grant && grant.Methods.Contains(method) && peer.Allows(method);

    internal static async Task<JsonElement> Call(IOperatorConnection? peer, string method, object parameters, CancellationToken token)
    {
        token.ThrowIfCancellationRequested();
        if (peer is null || !Allows(peer, method)) throw new GatewayException("denied");
        var reply = await peer.CallAsync(method, parameters, token);
        token.ThrowIfCancellationRequested();
        return reply;
    }

    internal static Dictionary<string, object> Recent(Dictionary<string, object> filters, string? cursor)
    {
        Dictionary<string, object> request = new(filters) { ["order"] = "recent", ["limit"] = 30 };
        if (cursor is not null) request["cursor"] = cursor;
        return request;
    }

    internal static bool Stale(GatewayException error) =>
        error.RemoteDetails is { } details && details.String("code") == "MEMORY_CURSOR_STALE";

    internal static async Task Pin(IOperatorConnection? peer, string id, string text, bool pinned, CancellationToken token)
    {
        var reply = await Call(peer, Method_memory_put, new { id, text, pinned }, token);
        if (reply.At("record").String("id") != id || reply.At("previousId").ValueKind != JsonValueKind.Undefined ||
            reply.At("record").At("pinned").ValueKind != (pinned ? JsonValueKind.True : JsonValueKind.False))
            throw new GatewayException("indeterminate");
    }

    internal static IEnumerable<JsonElement> Rows(JsonElement reply, string key) =>
        reply.At(key) is { ValueKind: JsonValueKind.Array } values ? values.EnumerateArray().ToArray() :
            throw new GatewayException("protocol");

    internal sealed record Record(string Id, string Name, string Summary, string Metadata, JsonElement Reference)
    {
        internal static Record? Parse(JsonElement row, bool search)
        {
            if (row.String(search ? "memory_id" : "id") is not { Length: > 0 } id) return null;
            var reference = search ? JsonSerializer.SerializeToElement(new { providerId = "metiq", id }) : row.At("reference");
            if (reference.String("id") != id) return null;
            var name = new[] { row.String("subject"), row.String("topic"), id }.First(s => !string.IsNullOrEmpty(s))!;
            var tags = row.At("tags") is { ValueKind: JsonValueKind.Array } values
                ? values.EnumerateArray().Where(v => v.ValueKind == JsonValueKind.String).Select(v => v.GetString()) : [];
            var metadata = string.Join(" · ", new[] { row.String("scope"), row.String("type") }.Concat(tags).Where(s => !string.IsNullOrEmpty(s)));
            return new(id, name, row.String(search ? "text" : "summary") ?? "", metadata, reference);
        }
    }

    internal sealed record Session(string Agent, string Key, string Id, string Name)
    {
        public string Label => $"{Name} ({Key}, {Id})";
        internal Dictionary<string, object> Parameters() => new() { ["agentId"] = Agent, ["sessionKey"] = Key, ["sessionId"] = Id };
        internal static Session? Parse(JsonElement row) =>
            row.String("agentId") is { Length: > 0 } agent && row.String("key") is { Length: > 0 } key &&
            row.String("sessionId") is { Length: > 0 } id ? new(agent, key, id, row.String("displayName") ?? key) : null;
    }

    internal sealed record ForgetTarget(string Id, string Name, string? Revision, string? Agent)
    {
        internal string Label => $"{Name} ({Id})";
        internal Dictionary<string, object> Parameters()
        {
            Dictionary<string, object> request = new() { ["id"] = Id };
            if (Revision is not null) request["expectedRevision"] = Revision;
            if (Agent is not null) request["agentId"] = Agent;
            return request;
        }
    }

    internal static async Task<JsonElement?> Forget(IOperatorConnection? peer, ForgetTarget target, bool confirmed,
        bool current, CancellationToken token) => confirmed && current
        ? await Call(peer, Method_memory_record_forget, target.Parameters(), token) : null;
}
