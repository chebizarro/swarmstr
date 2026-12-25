using System.Text.RegularExpressions;
using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public sealed record DesktopLink
{
    public Guid Profile { get; }
    public Destination Target { get; }
    private DesktopLink(Guid profile, Destination target) => (Profile, Target) = (profile, target);

    public static DesktopLink? Parse(string raw)
    {
        const string prefix = "metiq://open?";
        if (raw.Length > 2048 || !raw.StartsWith(prefix, StringComparison.Ordinal) ||
            raw.Any(c => c < 33 || c > 126 || c == '#')) return null;
        var fields = new Dictionary<string, string>(StringComparer.Ordinal);
        foreach (var field in raw[prefix.Length..].Split('&'))
        {
            var pair = field.Split('=');
            if (pair.Length != 2 || Decode(pair[0]) is not { } decodedKey ||
                decodedKey is not ("profile" or "section" or "session") ||
                Decode(pair[1]) is not { Length: > 0 } value || !fields.TryAdd(decodedKey, value)) return null;
        }
        if (!fields.TryGetValue("profile", out var id) || id.Length != 36 ||
            !Guid.TryParseExact(id, "D", out var profile) || !fields.TryGetValue("section", out var section) ||
            !WorkspaceState.RouteIds.Contains(section, StringComparer.Ordinal)) return null;
        var route = Enum.Parse<Route>(section, ignoreCase: true);
        var session = fields.GetValueOrDefault("session");
        if (session is not null && (route != Route.Chat || session.Length > 512 ||
            session.StartsWith("nsec1", StringComparison.OrdinalIgnoreCase) ||
            session.StartsWith("ncryptsec1", StringComparison.OrdinalIgnoreCase) ||
            !Regex.IsMatch(session, @"\A(?:[A-Za-z0-9_-]+|agent:[A-Za-z0-9_-][A-Za-z0-9_.-]*(?::[A-Za-z0-9_-][A-Za-z0-9_.-]*)+)\z", RegexOptions.CultureInvariant))) return null;
        return new(profile, new(route, session));
    }

    private static string? Decode(string field)
    {
        for (int i = 0; i < field.Length; i++)
            if (field[i] == '%')
            {
                if (i + 2 >= field.Length || !Uri.IsHexDigit(field[i + 1]) || !Uri.IsHexDigit(field[i + 2])) return null;
                i += 2;
            }
        return Uri.UnescapeDataString(field);
    }

    private string Feature => Target.Section switch
    {
        Route.Overview => DesktopContract.Feature.Feature_daemon_health,
        Route.Chat => DesktopContract.Feature.Feature_history,
        Route.Tasks => DesktopContract.Feature.Feature_task_read,
        Route.Routines => DesktopContract.Feature.Feature_routine_read,
        Route.Library => DesktopContract.Feature.Feature_artifact_library,
        Route.Capabilities => DesktopContract.Feature.Feature_plugins_read,
        Route.Connections => DesktopContract.Feature.Feature_channels_read,
        Route.Settings => DesktopContract.Feature.Feature_typed_settings_read,
        Route.Diagnostics => DesktopContract.Feature.Feature_capability_report,
        Route.Workspace => DesktopContract.Feature.Feature_worktree_list,
        _ => throw new InvalidOperationException("Unknown route")
    };

    public enum Resolution { Waiting, Unavailable, Navigate }

    public Resolution Resolve(bool loaded, bool known, bool authenticating, bool allowed,
        bool sessionsReady, bool sessionsAllowed, bool hasSession)
    {
        if (!loaded) return Resolution.Waiting;
        if (!known) return Resolution.Unavailable;
        if (authenticating) return Resolution.Waiting;
        if (!allowed) return Resolution.Unavailable;
        if (Target.Resource is null) return Resolution.Navigate;
        if (!sessionsAllowed) return Resolution.Unavailable;
        if (!sessionsReady) return Resolution.Waiting;
        return hasSession ? Resolution.Navigate : Resolution.Unavailable;
    }

    public Resolution Resolve(DaemonContext context) => Resolve(true,
        Guid.TryParse(context.Profile.Id, out var id) && id == Profile,
        context.Status is "connecting" or "loading" or "offline — reconnecting",
        context.AllowsDesktopRead(Feature), context.EntrySessionReadFinished,
        context.AllowsDesktopRead(DesktopContract.Feature.Feature_sessions),
        Target.Resource is { } key && HasSession(context, key));

    public static bool HasSession(DaemonContext context, string key) =>
        context.AllowsDesktopRead(DesktopContract.Feature.Feature_history) &&
        context.AllowsDesktopRead(DesktopContract.Feature.Feature_sessions) &&
        context.EntrySessionReadFinished && !context.SessionsSaved &&
        context.Sessions.At("sessions") is { ValueKind: JsonValueKind.Array } rows &&
        rows.EnumerateArray().Any(row => row.String("key") == key);
}

public static class QuickEntryHotkey
{
    public const string Off = "Global shortcut is off. Use Quick Entry from the menu or press Ctrl+Shift+J in Metiq.";
    public const string Unavailable = "Global shortcut is unavailable or in use. Use Quick Entry from the menu or press Ctrl+Shift+J in Metiq.";
    public static string Register(int digit, Func<uint, bool> register) =>
        digit is < 1 or > 9 ? Off : register((uint)('0' + digit)) ? "Global shortcut is active." : Unavailable;
}

public sealed class TalkHotkey
{
    public const string Off = "Global Talk toggle is off. Hold F8 in Talk.";
    public const string Unavailable = "Global Talk toggle is unavailable or in use. Hold F8 in Talk.";
    public static string Register(int digit, Func<uint, bool> register) =>
        digit is < 1 or > 9 ? Off : register((uint)('0' + digit))
            ? "Global Talk toggle is active. Press once to start a turn and again to end it." : Unavailable;

    public bool Held { get; private set; }
    public Task Press(bool turnRequested, Func<bool, Task> setTurn)
    {
        Held = !turnRequested;
        return setTurn(Held);
    }

    public void Reset() => Held = false;
}
