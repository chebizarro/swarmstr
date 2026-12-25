using System.Text.Json.Nodes;

namespace Metiq;

/// <summary>Owned by the binding's serial, non-UI store owner.</summary>
internal sealed class DesktopOutbox(DesktopStore store, DesktopCacheBinding binding)
{
    internal enum State { Queued, Sending, Acknowledged, Failed, Ambiguous }
    internal sealed record Row(string Id, string Session, string Body, State State);
    internal sealed record Reply(JsonObject? Receipt, bool FrameNotWritten = false, string? RpcErrorCode = null);
    internal delegate Reply Call(string method, JsonObject parameters);

    internal static bool Permits(State from, State to) => (from, to) switch
    {
        (State.Queued, State.Sending) => true,
        (State.Sending, State.Queued or State.Ambiguous or State.Acknowledged or State.Failed) => true,
        (State.Ambiguous, State.Acknowledged or State.Failed) => true,
        _ => false
    };

    private static long Now => DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();

    internal Guid Enqueue(string session, string text, string? agent, bool cacheAllowed)
    {
        session = session.Trim();
        var payload = new JsonObject { ["sessionKey"] = session, ["text"] = text.Trim() };
        if (!string.IsNullOrWhiteSpace(agent)) payload["agentId"] = agent.Trim().ToLowerInvariant();
        return store.EnqueueText(binding, session, payload.ToJsonString(), false, cacheAllowed, Now);
    }

    internal void Drain(DesktopCacheBinding authenticated, IReadOnlySet<string> idleSessions, bool reconcile, Call call)
    {
        if (authenticated != binding) return;
        var blocked = new HashSet<string>(StringComparer.Ordinal);
        foreach (var stored in store.OutboxRows(binding))
        {
            var row = stored;
            if (row.State == State.Sending)
            {
                if (!store.AdvanceOutbox(binding, row, State.Ambiguous, Now)) continue;
                row = row with { State = State.Ambiguous };
            }

            if (row.State == State.Ambiguous && reconcile)
            {
                var status = call("chat.submitStatus", new JsonObject { ["clientMessageId"] = row.Id });
                if (Settle(row, status.Receipt) == State.Acknowledged) continue;
            }
            if (!blocked.Add(row.Session) || row.State != State.Queued || !idleSessions.Contains(row.Session)) continue;
            if (JsonNode.Parse(row.Body) is not JsonObject parameters ||
                Field(parameters, "sessionKey") != row.Session || Field(parameters, "text") is null) continue;
            parameters["clientMessageId"] = row.Id;
            if (!store.AdvanceOutbox(binding, row, State.Sending, Now)) continue;
            row = row with { State = State.Sending };
            // Until a definitive result is committed, recovery treats sending
            // as ambiguous, including when the transport throws.
            var reply = call("chat.submit", parameters);
            if (reply.RpcErrorCode is "INVALID_REQUEST" or "NOT_LINKED" or "NOT_PAIRED")
                store.AdvanceOutbox(binding, row, State.Failed, Now, failure: reply.RpcErrorCode);
            else if (Settle(row, reply.Receipt) is null)
                store.AdvanceOutbox(binding, row, reply.FrameNotWritten ? State.Queued : State.Ambiguous, Now);
        }
    }

    private State? Settle(Row row, JsonObject? receipt)
    {
        if (receipt is null || Field(receipt, "clientMessageId") != row.Id || Field(receipt, "sessionKey") != row.Session)
            return null;
        string? reason = Field(receipt, "reason");
        State? next = Field(receipt, "state") switch
        {
            "accepted" when !string.IsNullOrEmpty(Field(receipt, "runId")) => State.Acknowledged,
            "rejected" when !string.IsNullOrEmpty(reason) => State.Failed,
            _ => null
        };
        return next is State state && store.AdvanceOutbox(binding, row, state, Now, receipt.ToJsonString(),
            state == State.Failed ? reason : null) ? state : null;
    }

    private static string? Field(JsonObject obj, string key) =>
        obj[key] is JsonValue value && value.TryGetValue<string>(out var result) ? result : null;
}
