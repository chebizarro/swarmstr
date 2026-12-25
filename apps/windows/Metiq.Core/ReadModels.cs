using System.Text.Json;

namespace Metiq;

public sealed class ChatPreview
{
    private readonly Dictionary<(string Session, string Run), Preview> runs = new();
    public Preview Apply(JsonElement payload)
    {
        var key = (payload.String("sessionKey") ?? throw new GatewayException("protocol"),
            payload.String("runId") ?? throw new GatewayException("protocol"));
        var state = payload.String("state");
        var seq = payload.At("seq").GetInt64();
        var current = runs.GetValueOrDefault(key) ?? new Preview("", "", -1, false, false, default, default);
        if (current.Terminal || current.Interrupted || seq <= current.Seq) return current;
        if (!Gateway.Valid("Chat", payload)) throw new GatewayException("protocol");
        var text = payload.String("deltaText");
        return runs[key] = current with
        {
            Text = state != "delta" || text is null ? current.Text :
                payload.At("replace").ValueKind == JsonValueKind.True ? text : current.Text + text,
            State = state!,
            Seq = seq,
            Terminal = state is "final" or "aborted" or "error",
            Message = payload.At("message").ValueKind == JsonValueKind.Undefined ? current.Message : payload.At("message"),
            Usage = payload.At("usage").ValueKind == JsonValueKind.Undefined ? current.Usage : payload.At("usage")
        };
    }

    public bool Interrupt()
    {
        bool changed = false;
        foreach (var (key, preview) in runs.ToArray())
        {
            if (preview.Terminal || preview.Interrupted) continue;
            runs[key] = preview with { Interrupted = true };
            changed = true;
        }
        return changed;
    }

    public sealed record Preview(string Text, string State, long Seq, bool Terminal, bool Interrupted,
        JsonElement Message, JsonElement Usage);
}

public sealed record ToolCard(string Session, string Turn, string Call, string Name, string Status, string? Detail, bool Terminal);

internal sealed class ToolCards
{
    private readonly List<ToolCard> rows = [];
    public IReadOnlyList<ToolCard> For(string session) => rows.Where(t => t.Session == session).ToArray();
    public void Clear() => rows.Clear();

    public bool Apply(string name, JsonElement payload)
    {
        if (payload.String("session_id") is not { Length: > 0 } session ||
            payload.String("turn_id") is not { Length: > 0 } turn ||
            payload.String("tool_call_id") is not { Length: > 0 } call ||
            payload.String("tool_name") is not { Length: > 0 } tool) return false;
        var index = rows.FindIndex(item => (item.Session, item.Turn, item.Call) == (session, turn, call));
        var existing = index < 0 ? null : rows[index];
        if (existing?.Terminal == true) return false;
        var update = name switch
        {
            "tool.start" => ("Running", existing?.Detail, false),
            "tool.progress" => (existing?.Status ?? "Preparing", payload.At("data").String("message") ?? existing?.Detail, false),
            "tool.result" => ("Finished", payload.String("result"), true),
            "tool.error" => ("Failed", payload.String("error"), true),
            _ => ((string?)null, (string?)null, false)
        };
        if (update.Item1 is not { } status) return false;
        var detail = update.Item2 is { Length: <= 65536 } text ? text : null;
        var card = new ToolCard(session, turn, call, tool, status, detail, update.Item3);
        if (index < 0)
        {
            if (rows.Count == 128) rows.RemoveAt(0);
            rows.Add(card);
        }
        else rows[index] = card;
        return true;
    }
}

public sealed record ReasoningCard(string Run, string Turn, string Text, bool Truncated = false);

internal sealed class ReasoningCards
{
    private readonly Dictionary<string, string> active = [];
    private readonly Dictionary<string, ReasoningCard> reasoning = [];
    private readonly Queue<(string Session, string Run)> retired = new();
    public ReasoningCard? For(string session) => reasoning.GetValueOrDefault(session);
    public string? ActiveFor(string session, string? savedRun) => active.GetValueOrDefault(session) ??
        (savedRun is not null && !retired.Contains((session, savedRun)) ? savedRun : null);
    public void Clear() { active.Clear(); reasoning.Clear(); retired.Clear(); }

    public bool ObserveChat(string session, JsonElement payload)
    {
        if (!Gateway.Valid("Chat", payload) || payload.String("runId") is not { Length: > 0 } run ||
            retired.Contains((session, run))) return false;
        if (payload.String("state") is "final" or "aborted" or "error")
        {
            Retire(session, run);
            if (active.GetValueOrDefault(session) != run) return false;
            active.Remove(session);
            reasoning.Remove(session);
            return true;
        }
        // Only the initial chat frame establishes the run. After a stream
        // gap or reconnect, do not infer a missing target from reasoning.
        if (payload.At("seq").TryGetInt64(out var sequence) && sequence == 0 &&
            payload.String("state") == "status" && active.GetValueOrDefault(session) != run)
        {
            if (active.TryGetValue(session, out var previous)) Retire(session, previous);
            active[session] = run;
            reasoning.Remove(session);
            return true;
        }
        return false;
    }

    private void Retire(string session, string run)
    {
        retired.Enqueue((session, run));
        if (retired.Count > 128) retired.Dequeue();
    }

    public bool Apply(string session, JsonElement payload)
    {
        if (payload.String("run_id") is not { Length: > 0 } run || active.GetValueOrDefault(session) != run ||
            payload.String("turn_id") is not { Length: > 0 } turn || payload.String("text") is not { Length: > 0 } delta)
            return false;
        var existing = For(session);
        if (existing?.Run != run || existing.Turn != turn) existing = null;
        if (existing?.Truncated == true) return false;
        var prior = existing?.Text ?? "";
        var overBudget = delta.Length > 32768 - prior.Length;
        reasoning[session] = overBudget ? new(run, turn, prior + "\n[Reasoning truncated]", true) : new(run, turn, prior + delta);
        return true;
    }
}

public sealed class HistoryCheckpoint(string session)
{
    private string? cursor;
    private JsonElement knownState;
    public object Request(bool deltaAllowed) => deltaAllowed && cursor is not null && knownState.ValueKind == JsonValueKind.Object
        ? new { sessionKey = session, cursor, knownState } : new { sessionKey = session };

    public (string Kind, JsonElement Entries) Accept(JsonElement reply)
    {
        var kind = reply.String("kind") ?? "legacy";
        if (kind is not ("full" or "delta" or "legacy") || kind == "delta" && cursor is null ||
            reply.String("sessionKey") is { } actual && actual != session)
            throw new GatewayException("protocol");
        var entries = reply.At(kind == "legacy" ? "entries" : "messages");
        if (entries.ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
        cursor = reply.String("deltaCursor");
        if (reply.At("stateRevision") is { ValueKind: not JsonValueKind.Undefined } revision || kind != "delta")
            knownState = reply.At("stateRevision");
        return (kind, entries);
    }
}
