using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public static class Capabilities
{
    public static ManagementAvailability Availability(IOperatorConnection? connection, string feature, string method) =>
        DesktopContract.Features.TryGetValue(feature, out var rule) && rule.Route == "capabilities"
            ? Availability(connection, rule, method)
            : ManagementAvailability.Unavailable;

    internal static ManagementAvailability Availability(IOperatorConnection? connection, DesktopContract.FeatureRule rule, string method)
    {
        if (connection?.ManagementGrant is not { } grant ||
            rule.GrantPredicate != "operator" || rule.MinimumDaemonBuild is not { } minimum ||
            rule.PlatformExceptions.ContainsKey("windows") || !ConnectionActions.BuildAtLeast(grant.Build, minimum) ||
            !rule.Methods.Contains(method) || !rule.Methods.All(grant.Methods.Contains) ||
            !rule.Events.All(connection.SupportsEvent))
            return ManagementAvailability.Unavailable;
        if (grant.Role != "operator" || !rule.AllScopes.All(scope => grant.Scopes.Contains(scope) ||
            grant.Scopes.Contains("operator.admin") || scope == "operator.read" && grant.Scopes.Contains("operator.write")) ||
            !rule.Methods.All(connection.Allows))
            return ManagementAvailability.Denied;
        return ManagementAvailability.Available;
    }

    public static Task<JsonElement> CallAsync(IOperatorConnection connection, string feature, string method,
        object parameters, CancellationToken cancel) =>
        DesktopContract.Features.TryGetValue(feature, out var rule) && rule.Route == "capabilities" ? CallAsync(connection, rule, method, parameters, cancel) :
            Task.FromException<JsonElement>(new GatewayException("unsupported"));

    internal static async Task<JsonElement> CallAsync(IOperatorConnection connection, DesktopContract.FeatureRule rule,
        string method, object parameters, CancellationToken cancel)
    {
        var admission = Availability(connection, rule, method);
        if (admission != ManagementAvailability.Available)
            throw new GatewayException(admission == ManagementAvailability.Denied ? "denied" : "unsupported");
        try { return await connection.CallAsync(method, parameters, cancel); }
        catch (GatewayException error) when (error.IsPermissionDenial) { throw new GatewayException("denied"); }
    }

    internal static (string Server, string FlowId)? CancelAuthorizationTarget(JsonElement row) =>
        row.String("flowState") == "pending" && row.String("serverName") is { Length: > 0 } server &&
        row.String("flowId") is { Length: > 0 } flowId ? (server, flowId) : null;

    public static Uri? AuthorizationUrl(string? value, string? descriptor)
    {
        static Uri? Origin(string? raw)
        {
            if (raw is null || !raw.StartsWith("https://", StringComparison.OrdinalIgnoreCase) ||
                raw.Any(c => c <= 32 || c >= 127 || c == '\\')) return null;
            var authority = raw[8..].Split('/', '?', '#')[0];
            if (authority.Contains('@') || authority.Contains('%') ||
                !Uri.TryCreate(raw, UriKind.Absolute, out var url) || url.Host.Length == 0 ||
                url.UserInfo.Length != 0 || url.Fragment.Length != 0) return null;
            return url;
        }
        var candidate = Origin(value);
        var expected = Origin(descriptor);
        return candidate is not null && expected is not null &&
            candidate.Host.Equals(expected.Host, StringComparison.OrdinalIgnoreCase) &&
            candidate.Port == expected.Port ? candidate : null;
    }

    public static string? Presentation(JsonElement descriptor) => descriptor.String("presentation") switch
    {
        null or "" or "card" => "Card",
        "full-bleed" => "Full Bleed",
        "frameless" => "Frameless",
        _ => null
    };

    public static async Task<long> UploadAsync(Stream stream, string slug,
        Func<string, object, Task<JsonElement>> send, CancellationToken cancel)
    {
        long size = stream.Length;
        if (size <= 0 || size > 256L * 1024 * 1024) throw new GatewayException("invalid_request");
        var begin = await send("skills.upload.begin", new { kind = "skill-archive", slug, sizeBytes = size });
        if (begin.String("uploadId") is not { Length: > 0 } uploadId || Number(begin, "receivedBytes") != 0)
            throw new GatewayException("protocol");
        var buffer = new byte[192 * 1024];
        for (long offset = 0; offset < size;)
        {
            int count = await stream.ReadAsync(buffer.AsMemory(0, (int)Math.Min(buffer.Length, size - offset)), cancel);
            if (count == 0) throw new GatewayException("invalid_request");
            string dataBase64 = Convert.ToBase64String(buffer, 0, count);
            var ack = await send("skills.upload.chunk", new { uploadId, offset, dataBase64 });
            offset += count;
            if (ack.String("uploadId") != uploadId || Number(ack, "receivedBytes") != offset)
                throw new GatewayException("protocol");
        }
        cancel.ThrowIfCancellationRequested();
        var result = await send("skills.upload.commit", new { uploadId });
        if (result.String("uploadId") != uploadId || Number(result, "receivedBytes") != size ||
            Number(result.At("verdicts"), "blockedCount") is not { } blocked)
            throw new GatewayException("protocol");
        return blocked;
    }

    private static long? Number(JsonElement item, string key) =>
        item.At(key) is { ValueKind: JsonValueKind.Number } number && number.TryGetInt64(out long result) ? result : null;
}
