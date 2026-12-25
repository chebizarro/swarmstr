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
    private readonly ToolCards tools = new();
    private readonly ReasoningCards reasoning = new();
    private static DesktopContract.FeatureRule ReasoningActivity => DesktopContract.Features[DesktopContract.Feature.Feature_reasoning];
    public ReasoningCard? ReasoningFor(string session) => Status == "ready" ? reasoning.For(session) : null;
    private static DesktopContract.FeatureRule ToolActivity => DesktopContract.Features[DesktopContract.Feature.Feature_tool_activity];
    public IReadOnlyList<ToolCard> ToolActivityFor(string session) => Status == "ready" ? tools.For(session) : [];
    private string? lastDurableDevice;
    public NativeProfile Profile { get; }
    public DesktopStorageLifecycle? Storage { get; }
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
        await DrainOutboxAsync(owner, reconcile: false);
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

    public async Task RestartAfterPreflightAsync(IOperatorConnection owner, CancellationToken cancel)
    {
        if (Connection != owner || Status != "ready" || restartPaused) throw new GatewayException("closed");
        try
        {
            await SettingsRestartBarrier.PauseAndWaitAsync(() => restartPaused = true, draining);
            if (Connection != owner || Status != "ready" || cancel.IsCancellationRequested)
            {
                if (Connection == owner) restartPaused = false;
                throw new GatewayException("closed");
            }
            var reply = await SettingsContract.CallAsync(owner, SettingsOperation.Restart, new { }, cancel);
            if (reply.At("scheduled").ValueKind != JsonValueKind.True) throw new GatewayException("indeterminate");
            ConfigRestartPending = false;
        }
        catch (GatewayException error) when (Connection == owner && (error.IsPermissionDenial || error.Code is "denied" or "unsupported" or "INVALID_REQUEST" or "UNAVAILABLE"))
        {
            restartPaused = false;
            await RefreshOutboxAsync();
            throw;
        }
    }

    private async Task DrainOutboxAsync(IOperatorConnection owner, bool reconcile)
    {
        if (restartPaused || !UseOutbox(owner) || owner.PairedDeviceId is null || Connection != owner) return;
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
    public JsonElement Sessions { get; private set; }

    internal string? SessionAgent(string? session) => session is not null && Sessions.At("sessions") is { ValueKind: JsonValueKind.Array } rows
        ? rows.EnumerateArray().FirstOrDefault(row => row.String("key") == session).String("agentId") : null;

    public Task RefreshSessionsAsync(CancellationToken cancel) => Connection is { } owner
        ? RefreshSessionsAsync(owner).WaitAsync(cancel) : Task.CompletedTask;
    public JsonElement Approvals { get; private set; }
    public string Status { get; private set; } = "disconnected";
    public event Action? Changed;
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

    public long CronRevision { get; private set; }
    public long HealthRevision { get; private set; }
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
                Connection = connection;
                Generation++;
                SetStatus("loading");
                var events = new[] { "chat", "sessions.changed", "exec.approval.requested", "exec.approval.resolved" }
                    .Where(connection.SupportsEvent).Concat(ConnectionActions.Events(connection)).Concat(Management.Events(connection)).Concat(SettingsContract.Events(connection)).Distinct().ToArray();
                var showTools = Management.Availability(connection, DesktopContract.Method.Method_events_subscribe, ToolActivity) == ManagementAvailability.Available;
                if (showTools) events = events.Concat(ToolActivity.Events).Distinct().ToArray();
                var showReasoning = Management.Availability(connection, DesktopContract.Method.Method_events_subscribe, ReasoningActivity) == ManagementAvailability.Available;
                if (showReasoning) events = events.Concat(ReasoningActivity.Events).Distinct().ToArray();
                if (events.Length > 0) await connection.SubscribeAsync(events, stop.Token);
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
                        if (showReasoning && item.Name == DesktopContract.Event.Event_chat &&
                            item.Payload.String("sessionKey") is { } chatSession && histories.ContainsKey(chatSession))
                            changed |= reasoning.ObserveChat(chatSession, item.Payload);
                        if (showReasoning && item.Name == DesktopContract.Event.Event_thinking_delta &&
                            item.Payload.String("session_key") is { } reasoningSession && histories.ContainsKey(reasoningSession))
                            changed |= reasoning.Apply(reasoningSession, item.Payload);
                        dirty |= item.Name is "exec.approval.requested" or "exec.approval.resolved";
                        if (item.Name == "config.updated") { ConfigRevision++; changed = true; }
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
    public DaemonContext Activate(NativeProfile profile)
    {
        if (quitting) throw new InvalidOperationException("Quitting.");
        if (contexts.TryGetValue(profile.Id, out var existing))
        {
            if (existing.Profile != profile) throw new InvalidDataException("Conflicting trust binding.");
            return existing;
        }
        var context = factory(profile);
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
