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
