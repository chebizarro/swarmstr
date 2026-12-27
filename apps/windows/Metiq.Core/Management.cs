using System.Text;
using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public enum ManagementOperation { Jobs, History, Run, Artifacts, Artifact, Preview, Health, Status, Usage, Doctor }
public sealed record ManagementField(string Id, string Text);
public sealed record ManagementResult(IReadOnlyList<ManagementField> Fields, bool Previewable = false)
{
    public bool Html { get; init; }
}
public sealed record ManagementGrant(string? Build, string Role, IReadOnlyList<string> Scopes,
                                     IReadOnlyCollection<string> Methods);
public enum ManagementAvailability { Available, Unavailable, Denied }

public static class Management
{
    private static bool HtmlMime(string? mime) =>
        string.Equals(mime?.Split(';', 2)[0].Trim(), "text/html", StringComparison.OrdinalIgnoreCase);
    private static (string Feature, string Method) Binding(ManagementOperation operation) => operation switch
    {
        ManagementOperation.Jobs => (DesktopContract.Feature.Feature_routine_read, DesktopContract.Method.Method_cron_list),
        ManagementOperation.History => (DesktopContract.Feature.Feature_routine_read, DesktopContract.Method.Method_cron_runs),
        ManagementOperation.Run => (DesktopContract.Feature.Feature_routine_run, DesktopContract.Method.Method_cron_run),
        ManagementOperation.Artifacts => (DesktopContract.Feature.Feature_artifact_library, DesktopContract.Method.Method_artifacts_list),
        ManagementOperation.Artifact => (DesktopContract.Feature.Feature_artifact_library, DesktopContract.Method.Method_artifacts_get),
        ManagementOperation.Preview => (DesktopContract.Feature.Feature_artifact_library, DesktopContract.Method.Method_artifacts_download),
        ManagementOperation.Health => (DesktopContract.Feature.Feature_daemon_health, DesktopContract.Method.Method_health),
        ManagementOperation.Status => (DesktopContract.Feature.Feature_daemon_health, DesktopContract.Method.Method_status),
        ManagementOperation.Usage => (DesktopContract.Feature.Feature_usage, DesktopContract.Method.Method_usage_status),
        ManagementOperation.Doctor => (DesktopContract.Feature.Feature_doctor, DesktopContract.Method.Method_diagnostics_doctor),
        _ => throw new ArgumentOutOfRangeException(nameof(operation))
    };

    internal static DesktopContract.FeatureRule Rule(ManagementOperation operation) =>
        DesktopContract.Features[Binding(operation).Feature];

    public static ManagementAvailability Availability(IOperatorConnection? connection, ManagementOperation operation) =>
        Availability(connection, Binding(operation).Method, Rule(operation));

    internal static ManagementAvailability Availability(IOperatorConnection? connection, string method,
                                                          DesktopContract.FeatureRule rule)
    {
        if (connection?.ManagementGrant is not { } grant || rule.MinimumDaemonBuild is null ||
            rule.PlatformExceptions.ContainsKey("windows") || rule.GrantPredicate != "operator" ||
            !ConnectionActions.BuildAtLeast(grant.Build, rule.MinimumDaemonBuild) ||
            !rule.Methods.Contains(method) ||
            !rule.Methods.All(grant.Methods.Contains) || !rule.Events.All(connection.SupportsEvent))
            return ManagementAvailability.Unavailable;
        if (grant.Role != "operator" || !rule.AllScopes.All(scope => grant.Scopes.Contains(scope) ||
            scope == "operator.read" && grant.Scopes.Contains("operator.write")) || !rule.Methods.All(connection.Allows))
            return ManagementAvailability.Denied;
        return ManagementAvailability.Available;
    }

    public static Task<ManagementResult> ReadAsync(IOperatorConnection connection, ManagementOperation operation,
                                                    string? id, CancellationToken cancel) =>
        ReadAsync(connection, operation, id, Rule(operation), cancel);

    internal static async Task<ManagementResult> ReadAsync(IOperatorConnection connection, ManagementOperation operation,
        string? id, DesktopContract.FeatureRule rule, CancellationToken cancel)
    {
        switch (Availability(connection, Binding(operation).Method, rule))
        {
            case ManagementAvailability.Unavailable: throw new GatewayException("unsupported");
            case ManagementAvailability.Denied: throw new GatewayException("denied");
        }
        object parameters = operation switch
        {
            ManagementOperation.Jobs => new { limit = 100 },
            ManagementOperation.History or ManagementOperation.Run => new { id = Required(id) },
            ManagementOperation.Artifact or ManagementOperation.Preview => new { artifactId = Required(id) },
            _ => new { }
        };
        return Project(operation, await connection.CallAsync(Binding(operation).Method, parameters, cancel), id);
    }

    public static async Task<byte[]> DownloadArtifactAsync(IOperatorConnection connection, string id, CancellationToken cancel)
    {
        var grant = Availability(connection, ManagementOperation.Preview);
        if (grant != ManagementAvailability.Available)
            throw new GatewayException(grant == ManagementAvailability.Denied ? "denied" : "unsupported");
        var reply = await connection.CallAsync(DesktopContract.Method.Method_artifacts_download, new { artifactId = Required(id) }, cancel);
        cancel.ThrowIfCancellationRequested();
        return ArtifactBytes(reply, id);
    }

    internal static byte[] ArtifactBytes(JsonElement reply, string id)
    {
        const int limit = 16 << 20; // artifacts.Store.MaxBlobBytes
        var metadata = reply.At("artifact");
        var encoded = reply.String("data");
        if (metadata.String("id") != id || reply.String("encoding") != "base64" ||
            encoded is null || encoded.Length > ((limit + 2) / 3) * 4)
            throw new GatewayException("protocol");
        try
        {
            var data = Convert.FromBase64String(encoded);
            if (data.Length > limit || Number(metadata, "sizeBytes") != data.Length) throw new GatewayException("protocol");
            return data;
        }
        catch (FormatException) { throw new GatewayException("protocol"); }
    }

    public static string ErrorText(GatewayException error) => error.IsPermissionDenial ?
        "The daemon denied access." : error.Code.ToUpperInvariant() switch
    {
        "DENIED" or "FORBIDDEN" or "UNAUTHORIZED" or "MISSING_SCOPE" or "AUTH_REQUIRED" => "The daemon denied access.",
        "UNSUPPORTED" => "Unavailable on this daemon build.",
        "INDETERMINATE" => "Run not confirmed. Check history before trying again.",
        _ => "Could not read a compatible response from the daemon."
    };

    private static string Required(string? value) => !string.IsNullOrEmpty(value) ? value : throw new GatewayException("protocol");
    private static long? Number(JsonElement item, string key) =>
        item.At(key) is { ValueKind: JsonValueKind.Number } number && number.TryGetInt64(out long result) ? result : null;

    internal static ManagementResult Project(ManagementOperation op, JsonElement payload, string? id = null)
    {
        List<ManagementField> rows = [];
        void Add(string label, string value) => rows.Add(new(label, value));
        void Count(JsonElement fields, string key, string label, string suffix = "")
        {
            if (Number(fields, key) is { } value) Add(label, $"{value}{suffix}");
        }

        switch (op)
        {
            case ManagementOperation.Jobs:
            case ManagementOperation.History:
            case ManagementOperation.Artifacts:
            case ManagementOperation.Doctor:
                var array = payload.At(op switch
                {
                    ManagementOperation.Jobs => "jobs", ManagementOperation.History => "runs",
                    ManagementOperation.Artifacts => "artifacts", _ => "checks"
                });
                if (array.ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
                var seen = new HashSet<string>(StringComparer.Ordinal);
                foreach (var item in array.EnumerateArray())
                {
                    var key = Required(item.String(op == ManagementOperation.History ? "run_id" : "id"));
                    if (!seen.Add(key)) throw new GatewayException("protocol");
                    var text = op switch
                    {
                        ManagementOperation.Jobs => Required(item.String("schedule")) +
                            (item.At("enabled").ValueKind == JsonValueKind.False ? " (disabled)" : ""),
                        ManagementOperation.History => Required(item.String("status")),
                        ManagementOperation.Artifacts => item.String("title") ?? key,
                        _ => DoctorText(key, item)
                    };
                    Add(key, text);
                }
                break;
            case ManagementOperation.Run:
                if (payload.At("ok").ValueKind != JsonValueKind.True || id != payload.At("run").String("job_id"))
                    throw new GatewayException("indeterminate");
                Add("Routine", "Run recorded.");
                break;
            case ManagementOperation.Artifact:
            case ManagementOperation.Preview:
                var artifact = payload.At("artifact");
                if (id is null || artifact.String("id") != id) throw new GatewayException("protocol");
                var mime = artifact.String("mimeType");
                if (op == ManagementOperation.Preview)
                {
                    var base64 = Required(payload.String("data"));
                    if ((mime != "text/plain" && !HtmlMime(mime)) || payload.String("encoding") != "base64" || base64.Length > 87384)
                        throw new GatewayException("protocol");
                    try
                    {
                        var bytes = Convert.FromBase64String(base64);
                        if (bytes.Length > 65536) throw new GatewayException("protocol");
                        Add("Preview", new UTF8Encoding(false, true).GetString(bytes));
                    }
                    catch (Exception e) when (e is FormatException or DecoderFallbackException) { throw new GatewayException("protocol"); }
                    return new(rows) { Html = HtmlMime(mime) };
                }
                Add("Artifact", artifact.String("title") ?? id);
                if (mime is not null) Add("Type", mime);
                Count(artifact, "sizeBytes", "Size", " bytes");
                return new(rows, (mime == "text/plain" || HtmlMime(mime)) && Number(artifact, "sizeBytes") is >= 0 and <= 65536);
            case ManagementOperation.Health:
                Add("Health", payload.At("ok").ValueKind switch
                {
                    JsonValueKind.True => "Healthy", JsonValueKind.False => "Unhealthy",
                    _ => throw new GatewayException("protocol")
                });
                break;
            case ManagementOperation.Status:
                Count(payload, "uptime_seconds", "Daemon Uptime", " s");
                if (rows.Count == 0) throw new GatewayException("protocol");
                break;
            case ManagementOperation.Usage:
                var totals = payload.At("totals");
                if (totals.ValueKind != JsonValueKind.Object) throw new GatewayException("protocol");
                Count(totals, "control_calls", "Control Calls");
                Count(totals, "chat_aborts", "Chat Aborts");
                Count(totals, "dm_inbound", "Messages Received");
                Count(totals, "dm_outbound", "Messages Sent");
                break;
        }
        return new(rows);
    }

    private static string DoctorText(string id, JsonElement item)
    {
        var status = Required(item.String("status"));
        var remediation = (id, status) switch
        {
            (_, "pass") => "",
            ("bootstrap", _) => " Ask the daemon operator to check the bootstrap file and its permissions.",
            ("relays", _) => " Configure the daemon’s read and write relays.",
            ("memory", _) => " Check whether a local memory index is configured.",
            ("admin", _) => " Check HTTP admin reachability from the daemon host.",
            _ => " Review this check with the daemon operator."
        };
        return $"{status}: {Required(item.String("message"))}{remediation}";
    }

    internal static IEnumerable<string> Events(IOperatorConnection connection) =>
        new[] { ManagementOperation.Jobs, ManagementOperation.Health }
            .Where(op => Availability(connection, op) == ManagementAvailability.Available)
            .SelectMany(op => Rule(op).Events);
}
