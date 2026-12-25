using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public enum InboxKind { Execution, Plugin, Question, Operator }
public sealed record InboxPrompt(InboxKind Kind, string Id, JsonElement Payload);

public static class DesktopInbox
{
    private sealed record Binding(string ReadFeature, string WriteFeature, string List, string Resolve, string? Rows);
    private static Binding Contract(InboxKind kind) => kind switch
    {
        InboxKind.Execution => new("approvals-read", "approvals-decide", "exec.approval.list", "exec.approval.resolve", null),
        InboxKind.Plugin => new("plugin-approvals", "plugin-approvals", "plugin.approval.list", "plugin.approval.resolve", "approvals"),
        InboxKind.Question => new("questions-read", "questions-answer", "question.list", "question.resolve", "questions"),
        InboxKind.Operator => new("operator-input", "operator-input", "operator.input.list", "operator.input.resolve", "pending"),
        _ => throw new ArgumentOutOfRangeException(nameof(kind))
    };

    public static ManagementAvailability ReadAvailability(IOperatorConnection? owner, InboxKind kind) =>
        Management.Availability(owner, Contract(kind).List, DesktopContract.Features[Contract(kind).ReadFeature]);
    public static ManagementAvailability WriteAvailability(IOperatorConnection? owner, InboxKind kind) =>
        Management.Availability(owner, Contract(kind).Resolve, DesktopContract.Features[Contract(kind).WriteFeature]);
    internal static IEnumerable<string> Events(IOperatorConnection owner) => Enum.GetValues<InboxKind>()
        .Where(kind => ReadAvailability(owner, kind) == ManagementAvailability.Available)
        .SelectMany(kind => DesktopContract.Features[Contract(kind).ReadFeature].Events);

    public static async Task<InboxPrompt[]> ReadAsync(IOperatorConnection owner, InboxKind kind, CancellationToken cancel)
    {
        var state = ReadAvailability(owner, kind);
        if (state != ManagementAvailability.Available) throw new GatewayException(state == ManagementAvailability.Denied ? "denied" : "unsupported");
        var contract = Contract(kind);
        var reply = await owner.CallAsync(contract.List, new { }, cancel);
        var rows = contract.Rows is { } key ? reply.At(key) : reply;
        if (rows.ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        return rows.EnumerateArray().Where(row => row.String("id") is { Length: > 0 } &&
            (kind == InboxKind.Operator || row.String("status") == "pending") &&
            row.At("expiresAtMs") is { ValueKind: JsonValueKind.Number } expiry && expiry.TryGetInt64(out var time) && time > now)
            .GroupBy(row => row.String("id")!, StringComparer.Ordinal).Where(group => group.Count() == 1)
            .Select(group => new InboxPrompt(kind, group.Key, group.Single())).ToArray();
    }

    public static async Task ResolveAsync(IOperatorConnection owner, InboxPrompt prompt, string decision, object? content,
                                          Func<bool> current, CancellationToken cancel)
    {
        var contract = Contract(prompt.Kind);
        if (!current() || WriteAvailability(owner, prompt.Kind) != ManagementAvailability.Available)
            throw new GatewayException("denied");
        var rows = await ReadAsync(owner, prompt.Kind, cancel);
        if (!current() || !rows.Any(row => row.Id == prompt.Id && JsonElement.DeepEquals(row.Payload, prompt.Payload)))
            throw new GatewayException("closed");
        object request = prompt.Kind switch
        {
            InboxKind.Execution when prompt.Payload.At("allowedDecisions").Strings().Contains(decision) =>
                new { id = prompt.Id, decision },
            InboxKind.Plugin when decision is "approve" or "deny" => new { id = prompt.Id, decision },
            InboxKind.Question when decision == "cancel" => new { id = prompt.Id, cancel = true },
            InboxKind.Question when decision == "answer" && content is not null => new { id = prompt.Id, answers = new { answers = content } },
            InboxKind.Operator when decision == "accept" && content is not null => new { id = prompt.Id, action = decision, content },
            InboxKind.Operator when decision is "accept" or "decline" or "cancel" => new { id = prompt.Id, action = decision },
            _ => throw new GatewayException("invalid-request")
        };
        cancel.ThrowIfCancellationRequested();
        var reply = await owner.CallAsync(contract.Resolve, request, cancel);
        bool confirmed = prompt.Kind switch
        {
            InboxKind.Execution => reply.At("ok").ValueKind == JsonValueKind.True && reply.String("id") == prompt.Id && reply.String("decision") == decision,
            InboxKind.Plugin => reply.String("id") == prompt.Id && reply.String("decision") == decision,
            InboxKind.Question => reply.String("status") == (decision == "cancel" ? "cancelled" : "answered"),
            _ => reply.At("ok").ValueKind == JsonValueKind.True
        };
        if (!confirmed) throw new GatewayException("indeterminate");
    }
}
