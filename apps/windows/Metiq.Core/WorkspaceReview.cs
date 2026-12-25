using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public enum ReviewRead { List, Status, Diff, SessionFiles, SessionFile }
public enum WorktreeAction { Create, Remove, Restore, GarbageCollect }

public static class WorkspaceReview
{
    private static (string Feature, string Method) Binding(ReviewRead operation) => operation switch
    {
        ReviewRead.List => (DesktopContract.Feature.Feature_worktree_list, DesktopContract.Method.Method_worktrees_list),
        ReviewRead.Status => (DesktopContract.Feature.Feature_worktree_review, DesktopContract.Method.Method_worktrees_status),
        ReviewRead.Diff => (DesktopContract.Feature.Feature_worktree_review, DesktopContract.Method.Method_worktrees_diff),
        ReviewRead.SessionFiles => (DesktopContract.Feature.Feature_session_touched_files, DesktopContract.Method.Method_sessions_files_list),
        ReviewRead.SessionFile => (DesktopContract.Feature.Feature_session_touched_files, DesktopContract.Method.Method_sessions_files_get),
        _ => throw new ArgumentOutOfRangeException(nameof(operation))
    };

    public static string Method(ReviewRead read) => Binding(read).Method;
    public static bool Allows(IOperatorConnection? peer, ReviewRead read)
    {
        var (feature, method) = Binding(read);
        return Gate(peer, feature, method) == ManagementAvailability.Available;
    }

    public static Task<JsonElement> ReadAsync(IOperatorConnection? peer, ReviewRead read, object parameters, CancellationToken cancel)
    {
        var (feature, method) = Binding(read);
        return Call(peer, feature, method, parameters, cancel);
    }

    private static string Method(WorktreeAction action) => action switch
    {
        WorktreeAction.Create => DesktopContract.Method.Method_worktrees_create,
        WorktreeAction.Remove => DesktopContract.Method.Method_worktrees_remove,
        WorktreeAction.Restore => DesktopContract.Method.Method_worktrees_restore,
        WorktreeAction.GarbageCollect => DesktopContract.Method.Method_worktrees_gc,
        _ => throw new ArgumentOutOfRangeException(nameof(action))
    };

    public static bool CanManage(IOperatorConnection? peer) =>
        Gate(peer, DesktopContract.Feature.Feature_worktree_manage, Method(WorktreeAction.Create)) == ManagementAvailability.Available;

    public static Task<JsonElement> ManageAsync(IOperatorConnection? peer, WorktreeAction action, object parameters,
        bool confirmed, CancellationToken cancel) => confirmed
            ? Call(peer, DesktopContract.Feature.Feature_worktree_manage, Method(action), parameters, cancel)
            : Task.FromException<JsonElement>(new GatewayException("confirmation_required"));

    private static ManagementAvailability Gate(IOperatorConnection? peer, string feature, string method) =>
        Management.Availability(peer, method, DesktopContract.Features[feature]);

    private static async Task<JsonElement> Call(IOperatorConnection? peer, string feature, string method,
                                                object parameters, CancellationToken cancel)
    {
        cancel.ThrowIfCancellationRequested();
        switch (Gate(peer, feature, method))
        {
            case ManagementAvailability.Unavailable: throw new GatewayException("unsupported");
            case ManagementAvailability.Denied: throw new GatewayException("denied");
        }
        try { return await peer!.CallAsync(method, parameters, cancel); }
        catch (GatewayException error) when (error.IsPermissionDenial) { throw new GatewayException("denied"); }
    }
}
