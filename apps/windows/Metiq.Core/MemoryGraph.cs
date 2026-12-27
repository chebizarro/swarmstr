using System.Text.Json;
using static Metiq.App.Gateway.DesktopContract.Method;

namespace Metiq;

internal sealed class MemoryGraph
{
    internal static readonly string[] WritableTypes = ["related_to", "supports", "refines", "part_of", "caused_by", "contradicts"];
    internal static readonly string[] Types = [..WritableTypes, "supersedes", "derived_from", "mentions"];

    internal sealed record Ref(string Kind, string Id)
    {
        internal static Ref? Parse(JsonElement row) => row.String("kind") is { } kind && row.String("id") is { Length: > 0 } id
            ? new(kind, id) : null;
        internal object Parameters => new { kind = Kind, id = Id };
    }

    internal sealed record Node(Ref Key, string Name, MemoryBrowser.Record? Record);
    internal sealed record Edge(string Id, string Revision, string Type, Ref Source, Ref Target, double? Confidence)
    {
        internal bool Editable => WritableTypes.Contains(Type);
        internal Dictionary<string, object> Mutation() => new() { ["id"] = Id, ["expectedRevision"] = Revision };
    }

    private readonly Dictionary<Ref, Node> nodes = [];
    private readonly Dictionary<string, Edge> edges = [];
    internal IReadOnlyDictionary<Ref, Node> Nodes => nodes;
    internal IEnumerable<Edge> VisibleEdges => edges.Values.Where(edge => nodes.ContainsKey(edge.Source) && nodes.ContainsKey(edge.Target));
    internal string? Cursor { get; private set; }
    internal bool Truncated { get; private set; }

    // Published instances are never changed by the page view. A cursor update
    // copies the admitted state before merging the next page off the UI thread.
    internal MemoryGraph WithPage(JsonElement page)
    {
        var next = new MemoryGraph { Truncated = Truncated };
        foreach (var (key, node) in nodes) next.nodes.Add(key, node);
        foreach (var (key, edge) in edges) next.edges.Add(key, edge);
        next.Append(page);
        return next;
    }

    internal void Append(JsonElement page)
    {
        foreach (var row in MemoryBrowser.Rows(page, "nodes"))
        {
            if (Ref.Parse(row) is not { } key || nodes.ContainsKey(key)) continue;
            var raw = row.At("record");
            if (key.Kind == "lineage" && raw.String("lineageId") == key.Id && MemoryBrowser.Record.Parse(raw, false) is { } record)
                nodes.Add(key, new(key, record.Name, record));
            else if (key.Kind == "entity" && row.String("label") is { } name)
                nodes.Add(key, new(key, name, null));
        }
        foreach (var row in MemoryBrowser.Rows(page, "edges"))
            if (row.String("id") is { } id && row.String("revision") is { } revision && row.String("type") is { } type &&
                Ref.Parse(row.At("source")) is { } source && Ref.Parse(row.At("target")) is { } target)
                edges.TryAdd(id, new(id, revision, type, source, target,
                    row.At("confidence") is { ValueKind: JsonValueKind.Number } value && value.TryGetDouble(out var number) ? number : null));
        Cursor = page.String("nextCursor");
        Truncated |= page.At("truncated").ValueKind == JsonValueKind.True;
    }

    internal static async Task Write(IOperatorConnection? peer, string method, Dictionary<string, object> parameters, CancellationToken token)
    {
        if (method is not (Method_memory_link_put or Method_memory_link_remove))
            throw new GatewayException("denied");
        var reply = await MemoryBrowser.Call(peer, method, parameters, token);
        if (method == Method_memory_link_remove)
        {
            if (reply.At("removed").ValueKind != JsonValueKind.True || reply.String("id") != parameters["id"] as string)
                throw new GatewayException("indeterminate");
        }
        else
        {
            var edge = reply.At("edge");
            if (edge.String("id") is not { Length: > 0 } id || edge.String("revision") is not { Length: > 0 } revision ||
                parameters.TryGetValue("expectedRevision", out var expected) &&
                    (StringComparer.Ordinal.Equals(expected as string, revision) || id != parameters["id"] as string))
                throw new GatewayException("indeterminate");
        }
    }
}
