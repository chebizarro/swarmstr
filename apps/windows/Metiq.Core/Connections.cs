using System.Text.Json;
using Metiq.App.Gateway;
using QRCoder;

namespace Metiq;

public static class ConnectionActions
{
    internal static readonly (string Method, string Feature)[] Reads =
    [
        ("channels.status", "channels-read"), ("channels.list", "channels-read"),
        ("channels.pairing.list", "sender-pairing"), ("device.pair.list", "device-management"),
        ("node.pair.list", "node-management")
    ];

    private static readonly (string Event, string Feature, string Read)[] Pushes =
    [
        ("channels.status.changed", "channels-live-status", "channels.status"),
        ("channel.pairing.requested", "sender-pairing", "channels.pairing.list"),
        ("channel.pairing.resolved", "sender-pairing", "channels.pairing.list"),
        ("device.pair.changed", "device-management", "device.pair.list"),
        ("node.pair.requested", "node-management", "node.pair.list"),
        ("node.pair.resolved", "node-management", "node.pair.list")
    ];

    internal static IEnumerable<string> Events(IOperatorConnection connection) =>
        Pushes.Where(p => connection.AllowsConnectionFeature(p.Feature)).Select(p => p.Event);

    internal static string? InvalidatedRead(IOperatorConnection connection, string name) =>
        Pushes.FirstOrDefault(p => p.Event == name && connection.AllowsConnectionFeature(p.Feature)).Read;

    internal static bool CanRead(IOperatorConnection connection, string method) =>
        Reads.Any(r => r.Method == method && connection.AllowsConnectionFeature(r.Feature)) ||
        (method == "channels.status" && connection.AllowsConnectionFeature("channels-live-status"));

    internal static bool Allows(string feature, string? version, string role,
        Func<string, bool> method, Func<string, bool> supportsEvent, Func<string, bool> scope) =>
        role == "operator" && DesktopContract.Features.TryGetValue(feature, out var rule) &&
        rule.Route == "connections" && rule.GrantPredicate == "operator" &&
        !rule.PlatformExceptions.ContainsKey("windows") && rule.MinimumDaemonBuild is { } minimum &&
        BuildAtLeast(version, minimum) &&
        rule.Methods.All(method) && rule.Events.All(supportsEvent) && rule.AllScopes.All(scope);

    internal static bool BuildAtLeast(string? actual, string minimum)
    {
        static string[] Parse(string value) => value.TrimStart('v').Split('+')[0].Split('-', 2);
        if (actual is null) return false;
        var a = Parse(actual);
        var b = Parse(minimum);
        if (!Version.TryParse(a[0], out var av) || !Version.TryParse(b[0], out var bv)) return false;
        if (av != bv) return av > bv;
        if (a.Length == 1 || b.Length == 1) return a.Length <= b.Length;
        var left = a[1].Split('.');
        var right = b[1].Split('.');
        for (var i = 0; i < Math.Min(left.Length, right.Length); i++)
        {
            if (left[i] == right[i]) continue;
            var ln = ulong.TryParse(left[i], out var l);
            var rn = ulong.TryParse(right[i], out var r);
            return ln && rn ? l > r : ln != rn ? rn : string.CompareOrdinal(left[i], right[i]) > 0;
        }
        return left.Length >= right.Length;
    }

    public static bool Destructive(string method) => method is
        "channels.stop" or "channels.leave" or "channels.logout" or "channels.pairing.dismiss" or "whatsappweb.logout" or
        "node.pair.reject" or "node.pair.remove" or "device.pair.reject" or "device.pair.remove" or
        "device.token.rotate" or "device.token.revoke";

    internal static bool CanDispatch(IOperatorConnection connection, string feature, string method, bool confirmed) =>
        (!Destructive(method) || confirmed) && connection.AllowsConnectionFeature(feature) &&
        DesktopContract.Features.TryGetValue(feature, out var rule) && rule.Methods.Contains(method);

    public static string LinkValue(JsonElement payload, string method)
    {
        var result = method is "whatsappweb.auth_qr" or "whatsappweb.auth_pair_code" ? payload.At("result") : payload;
        var field = method switch
        {
            "whatsappweb.auth_qr" => "qr", "whatsappweb.auth_pair_code" => "pairing_code",
            "device.pair.code" => "code", "device.token.rotate" => "token", _ => ""
        };
        return result.String(field) is { Length: > 0 } value ? value : throw new GatewayException("protocol");
    }

    public static byte[] QrPng(string value)
    {
        if (string.IsNullOrWhiteSpace(value) || value.Length > 2000) throw new GatewayException("protocol");
        using var data = QRCodeGenerator.GenerateQrCode(value, QRCodeGenerator.ECCLevel.M);
        using var png = new PngByteQRCode(data);
        return png.GetGraphic(4);
    }
}
