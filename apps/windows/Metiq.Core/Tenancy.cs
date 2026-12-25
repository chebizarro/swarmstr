using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public static class Tenancy
{
    public const string Badge = "user-badge", Roles = "user-roles", Agents = "agents-read", Picker = "agent-session-picker";

    private static DesktopContract.FeatureRule Rule(string feature) => DesktopContract.Features[feature];
    private static bool Known(string feature) => feature is Badge or Roles or Agents or Picker;
    public static ManagementAvailability Availability(IOperatorConnection? owner, string feature, string method) => Known(feature)
        ? Capabilities.Availability(owner, Rule(feature), method) : ManagementAvailability.Unavailable;

    public static async Task<JsonElement> CallAsync(DaemonContext context, IOperatorConnection owner,
        string feature, string method, object parameters, CancellationToken cancel)
    {
        if (!Known(feature) || context.Status != "ready" || context.Connection != owner) throw new GatewayException("unsupported");
        var result = await Capabilities.CallAsync(owner, Rule(feature), method, parameters, cancel);
        if (context.Connection != owner || cancel.IsCancellationRequested) throw new GatewayException("closed");
        return result;
    }
}
