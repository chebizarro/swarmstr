using System.Net.WebSockets;
using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

public enum Route { Overview, Chat, Tasks, Routines, Library, Capabilities, Connections, Settings, Diagnostics, Workspace }
public readonly record struct Destination(Route Section, string? Resource = null);

public sealed class WorkspaceState
{
    public static IReadOnlyList<string> RouteIds => DesktopContract.Routes;
    public Guid WindowId { get; } = Guid.NewGuid();
    public DaemonContext? Context { get; private set; }
    public Destination Destination { get; private set; }
    public string? ConversationAgent { get; private set; }
    public string Draft { get; set; } = "";
    public string? NewSessionAgent { get; set; }
    public JsonElement History => Destination.Resource is { } session ? Context?.HistoryFor(session) ?? default : default;
    public bool HistorySaved => Destination.Resource is { } session && Context?.HistorySaved(session) == true;
    public bool HasOlder => Destination.Resource is { } session && Context?.HasOlder(session) == true;
    private bool CacheAllowed => History.String("cachePolicy") == "allowed";
    public Task LoadOlderAsync() => Destination.Resource is { } session && Context is { } owner
        ? owner.LoadOlderAsync(session) : Task.CompletedTask;
    public bool Hidden { get; private set; }
    private long epoch;
    public long PresentationRevision => epoch;

    public void Navigate(DaemonContext? context, Destination destination, string? createdAgent = null)
    {
        if (Context != context) NewSessionAgent = null;
        if (Context != context || Destination != destination)
        {
            Draft = "";
            ConversationAgent = createdAgent ?? context?.SessionAgent(destination.Resource);
        }
        Context = context;
        Destination = destination;
        epoch++;
    }

    public bool CanAttach => CanSend && SteeringRun is null && Context?.CanAttach == true;

    public async Task<bool> SendAttachmentAsync(string text, Func<IReadOnlyList<string>, Task<string?>> open, CancellationToken cancel)
    {
        if (!CanAttach || Context is not { } context || Destination.Resource is not { } session) return false;
        var origin = (epoch, Context, Destination);
        return await context.SendAttachmentAsync(session, ConversationAgent, text.Trim(), open,
            () => origin == (epoch, Context, Destination) && !Hidden, cancel);
    }

    public bool CanEditChatControls => !Hidden && Destination is { Section: Route.Chat, Resource: not null } && Context?.CanEditChatControls == true;

    public async Task<bool> EditChatControlsAsync(Func<string, string[], Task<(string? Model, string? Thinking)?>> choose, CancellationToken cancel)
    {
        if (!CanEditChatControls || Context is not { } context || Destination.Resource is not { } session) return false;
        var origin = (epoch, Context, Destination);
        return await context.EditChatControlsAsync(session, choose, () => origin == (epoch, Context, Destination) && !Hidden, cancel);
    }

    public string? SteeringRun => !Hidden && Destination is { Section: Route.Chat, Resource: { } session }
        ? Context?.SteeringRun(session, History.At("inFlightRun").String("runId")) : null;

    public async Task<bool?> SteerAsync(string text, string run, CancellationToken cancel)
    {
        if (Destination is not { Section: Route.Chat, Resource: { } session } || Context is not { } context || Hidden) return null;
        var origin = (epoch, context, Destination);
        var result = await context.SteerAsync(session, run, text.Trim(), () => origin == (epoch, Context, Destination) && !Hidden, cancel);
        return origin == (epoch, Context, Destination) && !Hidden ? result : null;
    }

    public bool CanSend => !Hidden && Destination is { Section: Route.Chat, Resource: not null } &&
        Context?.CanSend(CacheAllowed) == true &&
        (Tenancy.Availability(Context.Connection, Tenancy.Agents, "agents.list") != ManagementAvailability.Available || ConversationAgent is not null);

    public async Task<bool> SendAsync(string text, CancellationToken cancel)
    {
        if (!CanSend || Context is not { } owner || Destination.Resource is not { } session ||
            string.IsNullOrWhiteSpace(text)) return false;
        var origin = (epoch, owner, Destination);
        await owner.SendAsync(session, text.Trim(), CacheAllowed, cancel, ConversationAgent);
        return origin == (epoch, Context, Destination) && !Hidden;
    }

    public void Hide() { Hidden = true; epoch++; }
    public void Show() { Hidden = false; epoch++; }

    public Task LoadHistoryAsync(CancellationToken cancel) =>
        Destination is { Section: Route.Chat, Resource: { } session } && Context is { } owner
            ? owner.RefreshHistoryAsync(session).WaitAsync(cancel) : Task.CompletedTask;
}

// Application/workspace callers and continuations run on the UI dispatcher;
// the gateway itself owns socket I/O and publishes data through a channel.
public sealed partial class DaemonContext
{
    private readonly Func<NativeProfile, CancellationToken, Task<IOperatorConnection>> dial;
    private readonly Func<TimeSpan, CancellationToken, Task> delay;
    private readonly CancellationTokenSource stop = new();
    private CancellationTokenSource? backoff;
    private Task? run;
    private bool networkChanged;
    private long pendingReviewGeneration = -1;

    internal bool ClaimPendingReview(IOperatorConnection owner, long generation, bool hasRows)
    {
        if (!hasRows || Status != "ready" || !ReferenceEquals(Connection, owner) || owner.Completion.IsCompleted ||
            Generation != generation || pendingReviewGeneration == generation) return false;
        pendingReviewGeneration = generation;
        return true;
    }
    private readonly ToolCards tools = new();
    private readonly List<JsonElement> mcpApps = [];
    public IReadOnlyList<JsonElement> McpApps => mcpApps;
    private readonly ReasoningCards reasoning = new();
    private static DesktopContract.FeatureRule Attachments => DesktopContract.Features[DesktopContract.Feature.Feature_attachments];
    internal bool CanAttach => Status == "ready" &&
        Management.Availability(Connection, DesktopContract.Method.Method_agent, Attachments) == ManagementAvailability.Available;

    internal async Task<bool> SendAttachmentAsync(string session, string? agent, string message,
        Func<IReadOnlyList<string>, Task<string?>> open, Func<bool> presentation, CancellationToken cancel)
    {
        if (!CanAttach || message.Length == 0 || Connection is not { MaxPayload: > 1024 } owner) return false;
        var generation = Generation;
        bool Current() => !cancel.IsCancellationRequested && generation == Generation && Connection == owner && presentation();
        var caps = (await owner.CallAsync(DesktopContract.Method.Method_diagnostics_capabilities, new { }, cancel)).At("agentAttachments");
        if (!Current()) return false;
        var max = caps.At("maxBytes");
        if (caps.At("inlineOnly").ValueKind != JsonValueKind.True || max.ValueKind != JsonValueKind.Number ||
            !max.TryGetInt32(out int daemonLimit) || daemonLimit <= 0) throw new GatewayException("unsupported");
        var types = caps.At("mimeTypes").Strings();
        var extensions = new List<string>();
        if (types.Contains("image/png")) extensions.Add(".png");
        if (types.Contains("image/jpeg")) extensions.AddRange([".jpeg", ".jpg"]);
        if (extensions.Count == 0) throw new GatewayException("unsupported");
        if (await open(extensions) is not { } path || !Current()) return false;
        int limit = Math.Min(daemonLimit, owner.MaxPayload - 1024);
        byte[] bytes = new byte[limit + 1];
        await using var stream = new FileStream(path, FileMode.Open, FileAccess.Read, FileShare.Read, 81920, useAsync: true);
        int size = await stream.ReadAtLeastAsync(bytes, bytes.Length, false, cancel);
        if (!Current()) return false;
        if (size == 0 || size > limit) throw new GatewayException("invalid-request");
        var mime = bytes.AsSpan(0, size).StartsWith(new byte[] { 137, 80, 78, 71, 13, 10, 26, 10 }) ? "image/png" :
            bytes.AsSpan(0, size).StartsWith(new byte[] { 255, 216, 255 }) ? "image/jpeg" : "";
        if (!types.Contains(mime) || mime.Length == 0) throw new GatewayException("invalid-request");
        var request = new Dictionary<string, object> { ["session_id"] = session, ["message"] = message, ["deliver"] = false,
            ["attachments"] = new[] { new { type = "image", mime_type = mime, base64 = Convert.ToBase64String(bytes, 0, size) } } };
        if (agent is not null) request["agent_id"] = agent;
        if (JsonSerializer.SerializeToUtf8Bytes(request).Length >= owner.MaxPayload - 512) throw new GatewayException("invalid-request");
        var reply = await owner.CallAsync(DesktopContract.Method.Method_agent, request, cancel);
        return Current() && reply.String("status") == "accepted" && reply.String("run_id") is { Length: > 0 };
    }

    private static DesktopContract.FeatureRule SessionControls => DesktopContract.Features[DesktopContract.Feature.Feature_session_controls];
    internal bool CanEditChatControls => Status == "ready" &&
        Management.Availability(Connection, DesktopContract.Method.Method_sessions_patch, SessionControls) == ManagementAvailability.Available;

    internal async Task<bool> EditChatControlsAsync(string session, Func<string, string[], Task<(string? Model, string? Thinking)?>> choose,
        Func<bool> presentation, CancellationToken cancel)
    {
        if (!CanEditChatControls || Connection is not { } owner) return false;
        var generation = Generation;
        bool Current() => generation == Generation && owner == Connection && presentation() && !cancel.IsCancellationRequested;
        var catalog = (await owner.CallAsync(DesktopContract.Method.Method_models_list, new { }, cancel)).At("models");
        if (!Current()) return false;
        if (catalog.ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
        var models = catalog.EnumerateArray().Select(row => row.String("id")).OfType<string>()
            .Where(id => !string.IsNullOrWhiteSpace(id)).Distinct(StringComparer.Ordinal).ToArray();
        if (await choose(session, models) is not { } selected || !Current()) return false;
        var patch = new Dictionary<string, string>();
        if (selected.Model is { } model && (model == "" || models.Contains(model))) patch["model"] = model;
        if (selected.Thinking is { } thinking) patch["thinking_level"] = thinking;
        if (patch.Count == 0) return false;
        var result = await owner.CallAsync(DesktopContract.Method.Method_sessions_patch, new { key = session, meta = patch }, cancel);
        if (!Current()) return false;
        if (result.At("ok").ValueKind != JsonValueKind.True || result.At("session").String("session_id") != session)
            throw new GatewayException("protocol");
        await RefreshHistoryAsync(session, invalidate: true);
        return Current();
    }

    private static DesktopContract.FeatureRule Steering => DesktopContract.Features[DesktopContract.Feature.Feature_targeted_steering];
    private static bool CanSteer(IOperatorConnection? connection) =>
        Management.Availability(connection, DesktopContract.Method.Method_sessions_steerActive, Steering) == ManagementAvailability.Available;

    internal string? SteeringRun(string session, string? savedRun) => Status == "ready" && CanSteer(Connection)
        ? reasoning.ActiveFor(session, savedRun) : null;

    internal static bool SteeringReceipt(JsonElement reply, string run, string input)
    {
        if (reply.String("runId") != run || reply.String("inputId") != input) throw new GatewayException("protocol");
        if (reply.String("status") == "rejected" && reply.String("reason") is "stale_run" or "target_ended") return false;
        if (reply.String("status") != "accepted" || reply.At("receiptPersisted").ValueKind != JsonValueKind.True)
            throw new GatewayException("protocol");
        return true;
    }

    private (string Session, string Run, string Text, string Key)? steeringRetry;

    internal async Task<bool?> SteerAsync(string session, string run, string text, Func<bool> presentation, CancellationToken cancel)
    {
        if (Status != "ready" || Connection is not { } owner || !CanSteer(owner) ||
            text.Length == 0 || System.Text.Encoding.UTF8.GetByteCount(text) > 16384) return null;
        var generation = Generation;
        bool Current() => !cancel.IsCancellationRequested && Connection == owner && generation == Generation && presentation();
        if (!Current()) return null;
        await owner.CallAsync(DesktopContract.Method.Method_users_self, new { }, cancel);
        if (!Current()) return null;
        var target = (await owner.CallAsync(DesktopContract.Method.Method_sessions_steerTarget, new { sessionKey = session }, cancel)).At("target");
        if (!Current()) return null;
        if (target.String("runId") != run || target.String("sessionId") is not { Length: > 0 } physical) return false;
        if (steeringRetry is not { } retry || (retry.Session, retry.Run, retry.Text) != (session, run, text))
            steeringRetry = retry = (session, run, text, Guid.NewGuid().ToString("N"));
        var reply = await owner.CallAsync(DesktopContract.Method.Method_sessions_steerActive,
            new { sessionKey = session, sessionId = physical, runId = run, message = text, idempotencyKey = retry.Key }, cancel);
        if (!Current()) return null;
        var accepted = SteeringReceipt(reply, run, retry.Key);
        if (steeringRetry?.Key == retry.Key) steeringRetry = null;
        return accepted;
    }

    private static DesktopContract.FeatureRule ReasoningActivity => DesktopContract.Features[DesktopContract.Feature.Feature_reasoning];
    public ReasoningCard? ReasoningFor(string session) => Status == "ready" ? reasoning.For(session) : null;
    private static DesktopContract.FeatureRule ToolActivity => DesktopContract.Features[DesktopContract.Feature.Feature_tool_activity];
    public IReadOnlyList<ToolCard> ToolActivityFor(string session) => Status == "ready" ? tools.For(session) : [];
    private string? lastDurableDevice;
    public NativeProfile Profile { get; }
    public DesktopStorageLifecycle? Storage { get; }
    internal long PendingEditRevision { get; private set; }
    internal void PendingEditsChanged() { PendingEditRevision++; Changed?.Invoke(); }
    internal void PendingEditApplied(DesktopPendingEdits.Target target, DesktopPendingEdits.Outcome outcome)
    {
        ConfigRestartPending |= outcome.RestartPending;
        if (outcome.State != "applied") return;
        if (target.TaskId is null) ConfigRevision++;
        else TasksRevision++;
    }
    private bool UseOutbox(IOperatorConnection connection) =>
        UsesOutbox(Storage?.Enabled == true, connection.Allows("chat.submit"), connection.Allows("chat.submitStatus"));
    internal static bool UsesOutbox(bool enabled, bool submit, bool status) => enabled && submit && status;

    internal bool CanSend(bool cacheAllowed)
    {
        if (stop.IsCancellationRequested) return false;
        if (Status == "ready" && Connection is { } connection)
            return UseOutbox(connection) && cacheAllowed ? connection.PairedDeviceId is not null : connection.Allows("agent");
        return Storage?.Enabled == true && lastDurableDevice is not null && cacheAllowed &&
            (Status == "offline — reconnecting" || Status == "connecting");
    }

    internal async Task SendAsync(string session, string text, bool cacheAllowed, CancellationToken cancel, string? agent = null)
    {
        if (!CanSend(cacheAllowed)) throw new GatewayException("unsupported");
        if (Status != "ready" || Connection is not { } owner)
        {
            var offlineGeneration = Generation;
            var rows = await Storage!.EnqueueAsync(lastDurableDevice!, session, text, authenticated: false, agent: agent);
            if (offlineGeneration == Generation) { outboxRows = rows; Changed?.Invoke(); }
            return;
        }
        if (!UseOutbox(owner) || !cacheAllowed)
        {
            var parameters = new Dictionary<string, string> { ["session_id"] = session, ["message"] = text };
            if (agent is not null) parameters["agent_id"] = agent;
            await owner.CallAsync("agent", parameters, cancel);
            return;
        }
        var queued = await Storage!.EnqueueAsync(owner.PairedDeviceId!, session, text, agent: agent);
        if (Connection == owner) { outboxRows = queued; Changed?.Invoke(); }
        await DrainOutboxAsync(owner, reconcile: false, explicitSend: true);
    }

    private IReadOnlyList<OutboxItem> outboxRows = Array.Empty<OutboxItem>();
    public IReadOnlyList<OutboxItem> OutboxRows => Storage?.Enabled == true ? outboxRows : Array.Empty<OutboxItem>();

    public async Task<OutboxActionResult> OutboxActionAsync(string session, string id, OutboxRowAction action, string? text)
    {
        var owner = Connection;
        var generation = Generation;
        var device = Status == "ready" ? owner?.PairedDeviceId : RetryableOfflineDevice();
        if (stop.IsCancellationRequested || Storage?.Enabled != true || device is null) return new(false);
        var (result, rows) = await Storage.ActAsync(device, session, id, action, text);
        if (generation != Generation || owner != Connection) return new(false);
        outboxRows = rows;
        Changed?.Invoke();
        if (result.Applied && action != OutboxRowAction.CopyToDraft && owner is not null)
            await DrainOutboxAsync(owner, reconcile: false);
        return result;
    }

    private string? RetryableOfflineDevice() =>
        Status is "offline — reconnecting" or "connecting" ? lastDurableDevice : null;

    public Task RefreshOutboxAsync() => Status == "ready" && Connection is { } owner
        ? DrainOutboxAsync(owner, reconcile: true) : Task.CompletedTask;

    private volatile bool restartPaused;
    private readonly HashSet<Task<IReadOnlyList<OutboxItem>>> draining = [];
    public bool ConfigRestartPending { get; set; }
    public long ConfigRevision { get; private set; }

    public Task<bool> RestartAsync(IOperatorConnection owner, Func<int, int, Task<bool>> confirm, CancellationToken cancel)
    {
        bool Current() => Connection == owner && Status == "ready";
        if (!Current() || restartPaused) throw new GatewayException("closed");
        async Task Resume()
        {
            if (!Current()) return;
            restartPaused = false;
            await RefreshOutboxAsync();
        }
        return SettingsRestartBarrier.RunAsync(() => restartPaused = true, async () =>
        {
            var reply = await SettingsContract.CallAsync(owner, SettingsOperation.Preflight, new { }, cancel);
            var running = reply.At("inFlightRuns");
            var active = reply.At("activeSessions");
            if (reply.At("ok").ValueKind != JsonValueKind.True ||
                running.ValueKind != JsonValueKind.Number || !running.TryGetInt32(out int runs) ||
                active.ValueKind != JsonValueKind.Number || !active.TryGetInt32(out int sessions)) throw new GatewayException("protocol");
            return Current() && !cancel.IsCancellationRequested && await confirm(runs, sessions);
        }, () => draining, async () =>
        {
            if (!Current()) throw new GatewayException("closed");
            try
            {
                var reply = await SettingsContract.CallAsync(owner, SettingsOperation.Restart, new { }, cancel);
                if (reply.At("scheduled").ValueKind != JsonValueKind.True) throw new GatewayException("indeterminate");
                if (Current()) ConfigRestartPending = false;
            }
            catch (GatewayException error) when (error.IsPermissionDenial || error.Code is "denied" or "unsupported" or "INVALID_REQUEST" or "UNAVAILABLE")
            {
                await Resume();
                throw;
            }
        }, Resume, cancel);
    }

    private async Task DrainOutboxAsync(IOperatorConnection owner, bool reconcile, bool explicitSend = false)
    {
        if ((NavigationOnly && !explicitSend) || restartPaused || !sessionsReconciled || !UseOutbox(owner) ||
            owner.PairedDeviceId is null || Connection != owner) return;
        var work = Storage!.DrainAsync(owner, reconcile, stop.Token, () => !restartPaused && Connection == owner);
        draining.Add(work);
        try
        {
            var rows = await work;
            if (Connection == owner)
            {
                outboxRows = rows;
                Changed?.Invoke();
            }
        }
        catch (Exception e) when (e is IOException or InvalidOperationException or UnauthorizedAccessException or
            Microsoft.Data.Sqlite.SqliteException or System.Security.Cryptography.CryptographicException)
        {
            // Keep the admission path fail-closed. A failed commit is not a legacy send.
        }
        finally { draining.Remove(work); }
    }

    public long Generation { get; private set; }
    public IOperatorConnection? Connection { get; private set; }
    internal bool NavigationOnly { get; set; }
    private bool sessionsReconciled;
    private IOperatorConnection? entrySessionReadOwner;
    public bool EntrySessionReadFinished => Connection is { } current && current == entrySessionReadOwner;
    public JsonElement Sessions { get; private set; }

    internal string? SessionAgent(string? session) => session is not null && Sessions.At("sessions") is { ValueKind: JsonValueKind.Array } rows
        ? rows.EnumerateArray().FirstOrDefault(row => row.String("key") == session).String("agentId") : null;

    public Task RefreshSessionsAsync(CancellationToken cancel) => Connection is { } owner
        ? RefreshSessionsAsync(owner).WaitAsync(cancel) : Task.CompletedTask;
    public JsonElement Approvals { get; private set; }
    public string Status { get; private set; } = "disconnected";
    public event Action? Changed;
    public event Action<IOperatorConnection, JsonElement>? MemorySyncEvent;
    private readonly Dictionary<string, JsonElement> connectionRows = new(StringComparer.Ordinal);
    private readonly Dictionary<string, long> connectionReadRevisions = new(StringComparer.Ordinal);
    private readonly Dictionary<string, string> connectionErrors = new(StringComparer.Ordinal);
    public JsonElement ConnectionSnapshot(string method) => connectionRows.GetValueOrDefault(method);
    public string? ConnectionError(string method) => connectionErrors.GetValueOrDefault(method);

    public async Task<JsonElement> ConnectionActionAsync(long origin, string feature, string method,
        object parameters, bool confirmed, string? refresh, CancellationToken cancel)
    {
        if (origin != Generation || Status != "ready" || Connection is not { } connection ||
            !ConnectionActions.CanDispatch(connection, feature, method, confirmed))
            throw new GatewayException("unsupported");
        try
        {
            var result = await connection.CallAsync(method, parameters, cancel);
            if (origin != Generation || Connection != connection)
                throw new GatewayException("closed");
            return result;
        }
        finally
        {
            if (refresh is not null && origin == Generation && Connection == connection &&
                ConnectionActions.CanRead(connection, refresh) && !stop.IsCancellationRequested)
                await RefreshConnectionAsync(connection, refresh);
        }
    }

    public long TasksRevision { get; private set; }
    private readonly Dictionary<string, string> statusRuns = new(StringComparer.Ordinal);
    public bool HasActiveRuns => statusRuns.Count > 0;
    public bool IsSessionResponding(string session) => Status == "ready" && statusRuns.ContainsValue(session);
    public event Action<string>? SessionCompleted;
    public bool AllowsDesktopRead(string feature)
    {
        var rule = DesktopContract.Features[feature];
        return Status == "ready" && rule.Methods.FirstOrDefault() is { } method &&
            Management.Availability(Connection, method, rule) == ManagementAvailability.Available;
    }

    public IEnumerable<string> RecentSessionKeys() =>
        AllowsDesktopRead(DesktopContract.Feature.Feature_sessions) &&
        Sessions.At("sessions") is { ValueKind: JsonValueKind.Array } rows
            ? rows.EnumerateArray().Select(row => row.String("key")).OfType<string>() : [];

    public long CronRevision { get; private set; }
    public long MemoryRevision { get; private set; }
    public long CanvasRevision { get; private set; }
    public long HealthRevision { get; private set; }
    public long InboxRevision { get; private set; }
    private readonly HashSet<(long, string)> pendingRoutines = [];

    public async Task<ManagementResult> RunRoutineAsync(string id, CancellationToken cancel)
    {
        if (Status != "ready" || Connection is not { } connection) throw new GatewayException("unsupported");
        var key = (Generation, id);
        if (!pendingRoutines.Add(key)) throw new GatewayException("indeterminate");
        try { return await Management.ReadAsync(connection, ManagementOperation.Run, id, cancel); }
        finally { pendingRoutines.Remove(key); }
    }

    public DaemonContext(NativeProfile profile, Func<NativeProfile, CancellationToken, Task<IOperatorConnection>> dial,
        Func<TimeSpan, CancellationToken, Task>? delay = null, DesktopStorageLifecycle? storage = null)
    {
        Profile = profile;
        Storage = storage;
        this.dial = dial;
        this.delay = delay ?? Task.Delay;
    }

    private void SetStatus(string state)
    {
        Status = state;
        Changed?.Invoke();
    }

    public void Start() => run ??= RunAsync();
    public void NetworkChanged()
    {
        networkChanged = true;
        backoff?.Cancel();
    }

    public async Task StopAsync()
    {
        stop.Cancel();
        if (run is not null) await run;
        if (Storage is not null) await Storage.CloseAsync();
    }

    private static bool Retry(string code) => code is "closed" or "transport" or "overflow" or "indeterminate" or "connect-timeout";
    private static string SafeStatus(string code) => code switch
    {
        "trust" => "trust rejected", "unpaired" => "unpaired", "vault-locked" => "vault locked",
        "protocol" or "read-limit" => "incompatible gateway", "unsupported" => "unsupported",
        "close-unconfirmed" => "close unconfirmed", _ => "access denied"
    };

    private async Task RunAsync()
    {
        int failures = 0;
        await RestoreSnapshotsAsync();
        while (!stop.IsCancellationRequested)
        {
            IOperatorConnection? connection = null;
            bool retry = true;
            using var snapshots = CancellationTokenSource.CreateLinkedTokenSource(stop.Token);
            snapshotToken = snapshots.Token;
            try
            {
                SetStatus("connecting");
                using (var deadline = CancellationTokenSource.CreateLinkedTokenSource(stop.Token))
                {
                    deadline.CancelAfter(TimeSpan.FromSeconds(20));
                    try { connection = await dial(Profile, deadline.Token); }
                    catch (OperationCanceledException) when (!stop.IsCancellationRequested)
                    { throw new GatewayException("connect-timeout"); }
                }
                stop.Token.ThrowIfCancellationRequested();
                if (savedDevice is not null && connection.PairedDeviceId != savedDevice)
                {
                    ResetSnapshots(keepSaved: false);
                    lastDurableDevice = null;
                    outboxRows = Array.Empty<OutboxItem>();
                    if (Storage is not null)
                        try { await Storage.RevokeCacheAsync(); } catch (Exception e) when (CacheFailure(e)) { }
                }
                stop.Token.ThrowIfCancellationRequested();
                mcpApps.Clear();
                Connection = connection;
                Generation++;
                SetStatus("loading");
                var events = new[] { "chat", "sessions.changed", "exec.approval.requested", "exec.approval.resolved" }
                    .Where(connection.SupportsEvent).Concat(ConnectionActions.Events(connection)).Concat(Management.Events(connection)).Concat(SettingsContract.Events(connection)).Concat(TasksContract.Events(connection)).Distinct().ToArray();
                const string memoryChanged = "memory.changed";
                bool subscribeMemory = MemoryBrowser.Allows(connection, DesktopContract.Method.Method_memory_list) &&
                    connection.SupportsEvent(memoryChanged);
                var showTools = Management.Availability(connection, DesktopContract.Method.Method_events_subscribe, ToolActivity) == ManagementAvailability.Available;
                bool showMcpApps = Capabilities.Availability(connection, DesktopContract.Feature.Feature_mcp_app_read,
                    DesktopContract.Method.Method_mcp_app_view) == ManagementAvailability.Available;
                if (MemorySyncCeremony.Supported(connection))
                    events = events.Append(MemorySyncCeremony.EventName).Distinct().ToArray();
                if (showMcpApps) events = events.Append(DesktopContract.Event.Event_mcp_app_viewCreated).Distinct().ToArray();
                if (showTools) events = events.Concat(ToolActivity.Events).Distinct().ToArray();
                var showReasoning = Management.Availability(connection, DesktopContract.Method.Method_events_subscribe, ReasoningActivity) == ManagementAvailability.Available;
                if (showReasoning) events = events.Concat(ReasoningActivity.Events).Distinct().ToArray();
                var inboxEvents = DesktopInbox.Events(connection).ToHashSet(StringComparer.Ordinal);
                events = events.Concat(inboxEvents).Distinct().ToArray();
                // Like GTK and macOS, do not treat an empty event grant as a
                // live read-only connection: these projections need invalidations.
                if (events.Length == 0 && !subscribeMemory) throw new GatewayException("unsupported");
                if (events.Length != 0) await connection.SubscribeAsync(events, stop.Token);
                if (subscribeMemory)
                {
                    // Capability advertisement does not grant access to private memory.
                    // Request it separately so its explicit denial cannot discard chat invalidations.
                    try { await connection.SubscribeAsync([memoryChanged], stop.Token); }
                    catch (GatewayException error) when (events.Length != 0 && error.IsRpcRejection &&
                        (error is { Code: "INVALID_REQUEST", RemoteMessage: "memory subscription not allowed" } or
                            { Code: "UNAVAILABLE", RemoteMessage: "memory subscription unavailable" })) { }
                }
                if (connection.Allows("exec.approval.list") &&
                    events.Contains("exec.approval.requested") && events.Contains("exec.approval.resolved"))
                    await RefreshApprovals(connection);
                foreach (var (method, _) in ConnectionActions.Reads)
                    if (ConnectionActions.CanRead(connection, method)) await RefreshConnectionAsync(connection, method);
                failures = 0;
                var device = UseOutbox(connection) ? connection.PairedDeviceId : null;
                if (lastDurableDevice != device) outboxRows = Array.Empty<OutboxItem>();
                lastDurableDevice = device;
                SetStatus("ready");
                _ = RefreshSessionsAsync(connection);
                foreach (var session in histories.Keys.ToArray()) _ = RefreshHistoryAsync(session, invalidate: true);
                while (await connection.Events.WaitToReadAsync(stop.Token))
                {
                    bool dirty = false, terminal = false, changed = false;
                    var invalidated = new HashSet<string>();
                    while (connection.Events.TryRead(out var item))
                    {
                        if (item.Name == MemorySyncCeremony.EventName && ReferenceEquals(Connection, connection))
                            MemorySyncEvent?.Invoke(connection, item.Payload);
                        if (item.Name == "chat" && AllowsDesktopRead(DesktopContract.Feature.Feature_history) &&
                            item.Payload.String("runId") is { Length: > 0 } runId &&
                            item.Payload.String("sessionKey") is { Length: > 0 } runSession)
                        {
                            var runState = item.Payload.String("state");
                            if (runState is "final" or "error" or "aborted")
                            {
                                if (statusRuns.TryGetValue(runId, out var bound) && bound == runSession)
                                {
                                    statusRuns.Remove(runId);
                                    changed = true;
                                    if (runState == "final") SessionCompleted?.Invoke(runSession);
                                }
                            }
                            else if ((runState is "delta" or "status") && statusRuns.Count < 128)
                                changed |= statusRuns.TryAdd(runId, runSession);
                        }
                        if (item.Name == "chat" && item.Payload.String("state") is "final" or "error" or "aborted")
                        {
                            terminal = true;
                            if (item.Payload.String("sessionKey") is { } key && histories.ContainsKey(key))
                                _ = RefreshHistoryAsync(key, invalidate: true);
                        }
                        if (item.Name == "sessions.changed")
                        {
                            _ = RefreshSessionsAsync(connection);
                            foreach (var session in histories.Keys.ToArray()) _ = RefreshHistoryAsync(session, invalidate: true);
                        }
                        if (showTools && ToolActivity.Events.Contains(item.Name) &&
                            item.Payload.String("session_id") is { } toolSession && histories.ContainsKey(toolSession))
                            changed |= tools.Apply(item.Name, item.Payload);
                        if ((showReasoning || CanSteer(connection)) && item.Name == DesktopContract.Event.Event_chat &&
                            item.Payload.String("sessionKey") is { } chatSession && histories.ContainsKey(chatSession))
                            changed |= reasoning.ObserveChat(chatSession, item.Payload);
                        if (showReasoning && item.Name == DesktopContract.Event.Event_thinking_delta &&
                            item.Payload.String("session_key") is { } reasoningSession && histories.ContainsKey(reasoningSession))
                            changed |= reasoning.Apply(reasoningSession, item.Payload);
                        if (showMcpApps && item.Name == DesktopContract.Event.Event_mcp_app_viewCreated &&
                            item.Payload.String("viewId") is { Length: > 0 } viewId &&
                            item.Payload.String("sessionKey") is { Length: > 0 } &&
                            item.Payload.At("expiresAtMs") is { ValueKind: JsonValueKind.Number } expiry &&
                            expiry.TryGetInt64(out long ms) && ms > DateTimeOffset.UtcNow.ToUnixTimeMilliseconds() &&
                            !mcpApps.Any(app => app.String("viewId") == viewId))
                        {
                            if (mcpApps.Count >= 256) mcpApps.RemoveAt(0);
                            mcpApps.Add(item.Payload.Clone());
                            changed = true;
                        }
                        if (inboxEvents.Contains(item.Name)) { InboxRevision++; changed = true; }
                        dirty |= item.Name is "exec.approval.requested" or "exec.approval.resolved";
                        if (item.Name is "task" or "task.suggestion" or "board.changed") { TasksRevision++; changed = true; }
                        if (item.Name == "config.updated") { ConfigRevision++; changed = true; }
                        if (item.Name == "memory.changed") { MemoryRevision++; changed = true; }
                        if (item.Name is "canvas.update" or "canvas.deleted") { CanvasRevision++; changed = true; }
                        if (item.Name is "cron.tick" or "cron.result") { CronRevision++; changed = true; }
                        if (item.Name is "health" or "shutdown") { HealthRevision++; changed = true; }
                        if (ConnectionActions.InvalidatedRead(connection, item.Name) is { } method) invalidated.Add(method);
                    }
                    if (terminal) await DrainOutboxAsync(connection, reconcile: false);
                    foreach (var method in invalidated) await RefreshConnectionAsync(connection, method);
                    if (dirty && connection.Allows("exec.approval.list")) await RefreshApprovals(connection);
                    else if (changed) Changed?.Invoke();
                }
                var reason = await connection.Completion.WaitAsync(stop.Token);
                if (!Retry(reason)) throw new GatewayException(reason);
            }
            catch (OperationCanceledException) when (stop.IsCancellationRequested) { }
            catch (Exception error) when (error is GatewayException or WebSocketException or IOException or NotSupportedException)
            {
                var code = error is GatewayException g ? g.Code :
                    error is WebSocketException ? "transport" : "unsupported";
                retry = Retry(code);
                if (!retry)
                {
                    ResetSnapshots(keepSaved: false);
                    lastDurableDevice = null;
                    outboxRows = Array.Empty<OutboxItem>();
                    if (Storage is not null && (error is GatewayException { IsPermissionDenial: true } || code is "NOT_PAIRED" or "NOT_LINKED"))
                        try { await Storage.RevokeCacheAsync(); } catch (Exception e) when (CacheFailure(e)) { }
                    SetStatus(SafeStatus(code));
                }
            }
            finally
            {
                snapshots.Cancel();
                Connection = null;
                restartPaused = false;
                Generation++;
                ResetSnapshots(keepSaved: retry && !stop.IsCancellationRequested);
                Approvals = default;
                statusRuns.Clear();
                tools.Clear();
                reasoning.Clear();
                connectionRows.Clear();
                connectionReadRevisions.Clear();
                connectionErrors.Clear();
                Changed?.Invoke();
                if (connection is not null)
                {
                    try { await connection.DisposeAsync(); }
                    catch (GatewayException e) when (e.Code == "close-unconfirmed")
                    { if (stop.IsCancellationRequested) throw; }
                }
            }
            if (stop.IsCancellationRequested || !retry) break;
            SetStatus("offline — reconnecting");
            if (networkChanged) { networkChanged = false; failures = 0; continue; }
            using var wait = CancellationTokenSource.CreateLinkedTokenSource(stop.Token);
            backoff = wait;
            try { await delay(TimeSpan.FromMilliseconds(Math.Min(30_000, 250 << Math.Min(failures++, 7))), wait.Token); }
            catch (OperationCanceledException) when (wait.IsCancellationRequested) { }
            finally { backoff = null; }
        }
        if (stop.IsCancellationRequested) SetStatus("disconnected");
    }

    private async Task RefreshConnectionAsync(IOperatorConnection connection, string method)
    {
        if (!ConnectionActions.CanRead(connection, method)) return;
        var origin = Generation;
        var revision = connectionReadRevisions.GetValueOrDefault(method) + 1;
        connectionReadRevisions[method] = revision;
        bool Current() => origin == Generation && Connection == connection &&
            connectionReadRevisions.GetValueOrDefault(method) == revision;
        try
        {
            var result = await connection.CallAsync(method, new { }, stop.Token);
            if (!Current()) return;
            if (result.ValueKind != JsonValueKind.Object) throw new GatewayException("protocol");
            connectionRows[method] = result;
            connectionErrors.Remove(method);
        }
        catch (GatewayException error)
        {
            if (!Current()) return;
            connectionRows.Remove(method);
            connectionErrors[method] = error.IsPermissionDenial ? "Unavailable — permission denied" : "Could not refresh this view";
        }
        Changed?.Invoke();
    }

    private async Task RefreshApprovals(IOperatorConnection connection)
    {
        var list = await connection.CallAsync("exec.approval.list", new { }, stop.Token);
        if (!Gateway.Valid("ApprovalListResult", list)) throw new GatewayException("protocol");
        var seen = new HashSet<string>(StringComparer.Ordinal);
        Approvals = JsonSerializer.SerializeToElement(list.EnumerateArray().Where(row => seen.Add(row.String("id")!)));
        Changed?.Invoke();
    }
}

public sealed class DesktopRegistry(Func<NativeProfile, DaemonContext> factory)
{
    private readonly Dictionary<string, DaemonContext> contexts = new(StringComparer.Ordinal);
    private bool quitting;
    public DaemonContext? Find(string id) => contexts.GetValueOrDefault(id);

    public DaemonContext Activate(NativeProfile profile, bool navigationOnly = false)
    {
        if (quitting) throw new InvalidOperationException("Quitting.");
        if (contexts.TryGetValue(profile.Id, out var existing))
        {
            if (existing.Profile != profile) throw new InvalidDataException("Conflicting trust binding.");
            if (!navigationOnly) existing.NavigationOnly = false;
            return existing;
        }
        var context = factory(profile);
        context.NavigationOnly = navigationOnly;
        contexts.Add(profile.Id, context);
        context.Start();
        return context;
    }
    public void NetworkChanged()
    {
        foreach (var context in contexts.Values) context.NetworkChanged();
    }
    public async Task DisconnectAsync(string id)
    {
        if (!contexts.TryGetValue(id, out var context)) return;
        try { await context.StopAsync(); }
        finally { contexts.Remove(id); }
    }
    public async Task QuitAsync()
    {
        quitting = true;
        try { await Task.WhenAll(contexts.Values.Select(c => c.StopAsync())); }
        finally { contexts.Clear(); }
    }
}
