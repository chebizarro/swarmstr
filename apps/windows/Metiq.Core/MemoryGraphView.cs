using System.Globalization;
using System.Text;

namespace Metiq;

// A render snapshot contains no XAML objects. Build it on a worker after the
// daemon admits a page, then publish the lists and the diagram once together.
internal sealed class MemoryGraphView
{
    internal const int Columns = 3, CellWidth = 176, CellHeight = 94;
    internal const int Width = Columns * CellWidth;
    private static readonly double[][] Patterns = [[], [7, 4], [2, 3], [10, 3, 2, 3], [4, 3], [13, 5], [1, 4], [8, 2, 2, 2], [5, 2, 1, 2]];

    internal sealed record Relation(string Name, MemoryGraph.Edge Edge);
    internal readonly record struct Point(double X, double Y);
    internal readonly record struct Segment(Point Start, Point End);

    internal MemoryGraph.Node[] Nodes { get; }
    internal MemoryGraph.Node[] Records { get; }
    internal Relation[] Relations { get; }
    internal string[] LinkTypes { get; }
    internal string PathData { get; }
    internal int Height => ((Nodes.Length + Columns - 1) / Columns) * CellHeight;
    private readonly Dictionary<MemoryGraph.Ref, int> positions;

    internal MemoryGraphView(MemoryGraph graph, CancellationToken cancellationToken)
    {
        Nodes = graph.Nodes.Values.ToArray();
        positions = new(Nodes.Length);
        for (int index = 0; index < Nodes.Length; index++) positions.Add(Nodes[index].Key, index);
        Records = Nodes.Where(node => node.Record is not null).ToArray();
        var relations = new List<Relation>();
        var types = new SortedSet<string>(StringComparer.Ordinal);
        var path = new StringBuilder();
        foreach (var edge in graph.VisibleEdges)
        {
            cancellationToken.ThrowIfCancellationRequested();
            var segment = Locate(edge);
            var pattern = Pattern(edge.Type);
            if (pattern.Count == 0) Append(path, segment.Start, segment.End);
            else AppendPattern(path, segment, pattern);
            relations.Add(new($"{graph.Nodes[edge.Source].Name} → {edge.Type} → {graph.Nodes[edge.Target].Name}", edge));
            types.Add(edge.Type);
        }
        Relations = relations.ToArray();
        LinkTypes = types.ToArray();
        PathData = path.ToString();
        cancellationToken.ThrowIfCancellationRequested();
    }

    internal static IReadOnlyList<double> Pattern(string type) => Patterns[Math.Max(0, Array.IndexOf(MemoryGraph.Types, type))];

    internal static Point Center(int index) => new((index % Columns + .5) * CellWidth, (index / Columns + .5) * CellHeight);

    internal Segment Locate(MemoryGraph.Edge edge) => new(Center(positions[edge.Source]), Center(positions[edge.Target]));

    // Generate invariant path commands only from layout coordinates. Labels
    // and other daemon-supplied strings never enter the geometry markup.
    private static void Append(StringBuilder path, Point a, Point b) =>
        path.Append(CultureInfo.InvariantCulture, $"M {a.X:0.##},{a.Y:0.##} L {b.X:0.##},{b.Y:0.##} ");

    private static void AppendPattern(StringBuilder path, Segment segment, IReadOnlyList<double> pattern)
    {
        var a = segment.Start;
        double dx = segment.End.X - a.X, dy = segment.End.Y - a.Y;
        double distance = Math.Sqrt(dx * dx + dy * dy);
        Point At(double offset) => new(a.X + dx * offset / distance, a.Y + dy * offset / distance);
        // Bound very long cross-row edges without expanding thousands of dashes per edge.
        double scale = Math.Max(1, distance / 256), offset = 0;
        for (int index = 0; offset < distance; index = (index + 1) % pattern.Count)
        {
            double next = Math.Min(distance, offset + pattern[index] * scale);
            if (index % 2 == 0) Append(path, At(offset), At(next));
            offset = next;
        }
    }
}
