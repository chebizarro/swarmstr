using System.Net.WebSockets;
using System.Text.Json;

namespace Metiq.Conformance;

// Test-only relay double: retains and replays the fixture daemon's opaque signed
// envelopes. The daemon's existing Nostr implementation owns signing and
// verification. No app dependency, websocket auth or production relay semantics.
internal sealed class ReplayRelay
{
    private const int EventLimit = 4096;
    private readonly Dictionary<string, JsonElement> events = new(StringComparer.Ordinal);

    internal async Task RunAsync(WebSocket socket, CancellationToken cancel)
    {
        try
        {
            while (!cancel.IsCancellationRequested)
            {
                var (frame, _) = await LoopbackServer.Read(socket, cancel);
                if (frame.ValueKind == JsonValueKind.Undefined) break;
                var parts = frame.EnumerateArray().ToArray();
                if (parts.Length < 2) continue;
                switch (parts[0].GetString())
                {
                    case "EVENT":
                        var entry = parts[1];
                        var id = entry.String("id");
                        Check.That(id is { Length: 64 }, "fixture event missing ID");
                        bool accepted;
                        lock (events)
                        {
                            Check.That(events.Count < EventLimit, "fixture relay capacity exceeded");
                            accepted = events.TryAdd(id!, entry);
                        }
                        await LoopbackServer.Send(socket, new object[] { "OK", id!, accepted, accepted ? "" : "duplicate" }, cancel);
                        break;
                    case "REQ":
                        JsonElement[] snapshot;
                        lock (events)
                            snapshot = events.Values.OrderByDescending(e => e.At("created_at").GetInt64())
                                .ThenBy(e => e.String("id"), StringComparer.Ordinal).ToArray();
                        var seen = new HashSet<string>(StringComparer.Ordinal);
                        foreach (var filter in parts.Skip(2))
                        {
                            var limit = filter.At("limit") is { ValueKind: JsonValueKind.Number } value
                                ? Math.Clamp(value.GetInt32(), 0, EventLimit) : EventLimit;
                            foreach (var candidate in snapshot.Where(e => Matches(filter, e)).Take(limit))
                                if (seen.Add(candidate.String("id")!))
                                    await LoopbackServer.Send(socket, new object[] { "EVENT", parts[1], candidate }, cancel);
                        }
                        await LoopbackServer.Send(socket, new object[] { "EOSE", parts[1] }, cancel);
                        break;
                    case "CLOSE":
                        break; // No realtime subscription is opened by this double.
                    default:
                        throw new InvalidDataException("Unexpected fixture relay operation.");
                }
            }
        }
        catch (Exception e) when (e is WebSocketException or OperationCanceledException) { }
    }

    private static bool Matches(JsonElement filter, JsonElement candidate)
    {
        foreach (var field in filter.EnumerateObject())
        {
            switch (field.Name)
            {
                case "kinds":
                    if (!field.Value.EnumerateArray().Any(x => JsonElement.DeepEquals(x, candidate.At("kind")))) return false;
                    break;
                case "ids":
                case "authors":
                    var encoded = candidate.String(field.Name == "ids" ? "id" : "pubkey")!;
                    if (!field.Value.EnumerateArray().Any(x => encoded.StartsWith(x.GetString()!, StringComparison.Ordinal))) return false;
                    break;
                case "since":
                    if (candidate.At("created_at").GetInt64() < field.Value.GetInt64()) return false;
                    break;
                case "until":
                    if (candidate.At("created_at").GetInt64() > field.Value.GetInt64()) return false;
                    break;
                case "limit":
                    break;
                case { Length: > 1 } name when name[0] == '#':
                    if (!candidate.At("tags").EnumerateArray().Any(tag => tag.GetArrayLength() >= 2 &&
                        tag[0].GetString() == name[1..] &&
                        field.Value.EnumerateArray().Any(value => JsonElement.DeepEquals(value, tag[1])))) return false;
                    break;
                default:
                    return false;
            }
        }
        return true;
    }
}
