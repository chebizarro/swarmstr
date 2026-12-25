using Metiq.App.Gateway;

namespace Metiq;

public sealed record DesktopNotificationRoute
{
    public string Profile { get; }
    public string Section { get; }
    public string? Session { get; }

    private DesktopNotificationRoute(string profile, string section, string? session)
        => (Profile, Section, Session) = (profile, section, session);

    public static DesktopNotificationRoute? Parse(IReadOnlyDictionary<string, string> args)
    {
        if (!args.TryGetValue("profile", out var profile) || !Guid.TryParseExact(profile, "D", out _) ||
            !args.TryGetValue("section", out var section)) return null;
        if (section == "inbox" && args.Count == 2) return new(profile, section, null);
        if (section == "session" && args.Count == 3 && args.TryGetValue("session", out var key) &&
            !string.IsNullOrWhiteSpace(key) && System.Text.Encoding.UTF8.GetByteCount(key) <= 512 &&
            !key.Any(char.IsControl)) return new(profile, section, key);
        return null;
    }

    public static DesktopNotificationRoute? Create(string profile, string? session = null)
    {
        var args = new Dictionary<string, string> { ["profile"] = profile, ["section"] = session is null ? "inbox" : "session" };
        if (session is not null) args["session"] = session;
        return Parse(args);
    }

    public Dictionary<string, string> Arguments()
    {
        var args = new Dictionary<string, string> { ["profile"] = Profile, ["section"] = Section };
        if (Session is not null) args["session"] = Session;
        return args;
    }

    public Destination? Destination(DaemonContext? context)
    {
        if (context?.Profile.Id != Profile || context.Status != "ready") return null;
        if (Section == "inbox" && context.AllowsDesktopRead(DesktopContract.Feature.Feature_approvals_read) &&
            context.Approvals.ValueKind == System.Text.Json.JsonValueKind.Array) return new(Route.Overview);
        if (Session is { } key && context.AllowsDesktopRead(DesktopContract.Feature.Feature_history) &&
            context.AllowsDesktopRead(DesktopContract.Feature.Feature_sessions) &&
            context.Sessions.At("sessions") is { ValueKind: System.Text.Json.JsonValueKind.Array } rows &&
            rows.EnumerateArray().Any(row => row.String("key") == key)) return new(Route.Chat, key);
        return null;
    }

    public static bool Local(string feature) =>
        DesktopContract.Features.TryGetValue(feature, out var rule) && rule.Status == "local" &&
        rule.GrantPredicate == "local" && !rule.PlatformExceptions.ContainsKey("windows");
}
