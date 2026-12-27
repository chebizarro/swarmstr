using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

internal static class TasksContract
{
    internal const string Read = "task-read", Actions = "task-actions", Edit = "task-edit", Plans = "plan-read",
        Boards = "board-read", Suggestions = "task-suggestions", Subagents = "subagent-read",
        SubagentControls = "subagent-controls", BoardData = "board-native-data",
        BoardAction = "board-native-action", BoardGrant = "board-native-grant";
    internal static bool Allows(IOperatorConnection? owner, string feature, string method) =>
        Capabilities.Availability(owner, DesktopContract.Features[feature], method) == ManagementAvailability.Available;
    internal static bool LocalOrder => DesktopContract.Features["task-order"].GrantPredicate == "local";

    internal static IEnumerable<string> Events(IOperatorConnection owner) =>
        new[] { Read, Plans, Boards, Suggestions, Subagents, "canvas-read", "canvas-delete-refresh" }.Select(id => DesktopContract.Features[id])
            .Where(rule => rule.Methods.All(method => Capabilities.Availability(owner, rule, method) == ManagementAvailability.Available))
            .SelectMany(rule => rule.Events).Distinct();

    internal static Task<JsonElement> Call(IOperatorConnection owner, string feature, string method, object args, CancellationToken cancel) =>
        Capabilities.CallAsync(owner, DesktopContract.Features[feature], method, args, cancel);

    internal static async Task<string> Save(DaemonContext context, IOperatorConnection? owner, JsonElement snapshot,
        string title, string instructions, CancellationToken cancel)
    {
        var online = context.Status == "ready";
        if (online ? (owner is null || context.Connection != owner || !Allows(owner, Edit, "tasks.update")) :
            context.Storage?.PendingDevice is null)
            throw new GatewayException("denied");
        var id = snapshot.String("task_id") ?? throw new GatewayException("protocol");
        var revision = snapshot.GetProperty("revision");
        var changes = new Dictionary<string, string>();
        if (snapshot.String("title") != title) changes.Add("title", title);
        if (snapshot.String("instructions") != instructions) changes.Add("instructions", instructions);
        if (changes.Count == 0) return "applied";
        if (context.Storage is not { Enabled: true } storage)
        {
            await Call(owner!, Edit, "tasks.update", new { task_id = id, expected_revision = revision, changes }, cancel);
            return "applied";
        }
        var device = online ? owner?.PairedDeviceId : storage.PendingDevice;
        if (device is null) throw new GatewayException("closed");
        var now = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var payload = JsonSerializer.SerializeToElement(changes);
        await storage.UsePendingEditsAsync(device, edits => {
            cancel.ThrowIfCancellationRequested();
            return edits.Save(new(id), revision, JsonSerializer.SerializeToElement(
                changes.Keys.ToDictionary(key => key, key => snapshot.TryGetProperty(key, out var value) ? value : JsonSerializer.SerializeToElement<object?>(null))), payload, now);
        });
        context.PendingEditsChanged();
        return "pending";
    }
}

internal static class NativeBoardContract
{
    internal static object? ActionParameters(JsonElement widget, string action)
    {
        if (widget.String("grantState") != "granted" || widget.String("viewTicket") is not { Length: > 0 } ticket ||
            widget.At("nativeDescriptor").At("actionVerbs") is not { ValueKind: JsonValueKind.Array } actions ||
            !actions.EnumerateArray().Any(value => value.ValueKind == JsonValueKind.String && value.GetString() == action))
            return null;
        return new { ticket, action };
    }

    internal static string? BindingText(JsonElement reply) => reply.At("result") switch {
        { ValueKind: JsonValueKind.Undefined } => null,
        { ValueKind: JsonValueKind.String } text => text.GetString(),
        var value => value.GetRawText()
    };
}

internal sealed class TaskVisualOrder
{
    private readonly List<string> ids = [];
    internal IReadOnlyList<string> Ids => ids;
    internal void Reconcile(IEnumerable<string> authoritative)
    {
        var incoming = authoritative.Distinct(StringComparer.Ordinal).ToArray();
        ids.RemoveAll(id => !incoming.Contains(id, StringComparer.Ordinal));
        var seen = ids.ToHashSet(StringComparer.Ordinal);
        ids.AddRange(incoming.Where(seen.Add));
    }
    internal void Move(string id, int delta)
    {
        var from = ids.IndexOf(id);
        if (from < 0 || from + delta < 0 || from + delta >= ids.Count) return;
        (ids[from], ids[from + delta]) = (ids[from + delta], ids[from]);
    }
}
