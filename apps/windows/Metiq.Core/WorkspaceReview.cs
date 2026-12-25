using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public static class WorkspaceReview
{
    public static Task<JsonElement> ListAsync(IOperatorConnection? peer, CancellationToken cancel) =>
        Read(peer, DesktopContract.Feature.Feature_worktree_list, DesktopContract.Method.Method_worktrees_list, new { }, cancel);
    public static Task<JsonElement> StatusAsync(IOperatorConnection? peer, string id, CancellationToken cancel) =>
        Read(peer, DesktopContract.Feature.Feature_worktree_review, DesktopContract.Method.Method_worktrees_status, new { id }, cancel);
    public static Task<JsonElement> DiffAsync(IOperatorConnection? peer, string id, string? cursor, CancellationToken cancel) =>
        Read(peer, DesktopContract.Feature.Feature_worktree_review, DesktopContract.Method.Method_worktrees_diff, cursor is null ? new { id } : new { id, cursor }, cancel);

    private static Task<JsonElement> Read(IOperatorConnection? peer, string feature, string method,
                                         object parameters, CancellationToken cancel)
    {
        var rule = DesktopContract.Features[feature];
        if (peer?.ManagementGrant is not { } grant || rule.MinimumDaemonBuild is null ||
            rule.PlatformExceptions.ContainsKey("windows") || !rule.Methods.Contains(method) ||
            !ConnectionActions.BuildAtLeast(grant.Build, rule.MinimumDaemonBuild) ||
            !rule.Methods.All(grant.Methods.Contains)) throw new GatewayException("unsupported");
        if (grant.Role != "operator" || !rule.Methods.All(peer.Allows)) throw new GatewayException("denied");
        return peer.CallAsync(method, parameters, cancel);
    }
}
