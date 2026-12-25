using System.Runtime.Versioning;
using System.Text.Json;
using System.Text.Json.Nodes;

namespace Metiq;

public enum OutboxRowAction { Edit, Dismiss, CopyToDraft }
public sealed record OutboxItem(string Id, string Session, string Text, string Status,
    bool CanEdit, bool CanDismiss, bool CanCopy);
public sealed record OutboxActionResult(bool Applied, string? Draft = null);

/// <summary>Per-binding metadata and serialized, non-UI SQLCipher ownership.</summary>
public sealed class DesktopStorageLifecycle
{
    public const string DuplicateWarning = "The original may already have been sent. Sending this draft creates a new message and may duplicate it.";
    public const string Notice = "Saves eligible chat data and queued messages on this device in an encrypted store. Offline data may not reflect access revoked while disconnected.";
    private sealed record Metadata(bool? Choice, string? Service, string? Device);
    private readonly string root, metadataFile;
    private readonly NativeProfile profile;
    private readonly IDesktopCacheVault vault;
    private readonly SemaphoreSlim writer = new(1);
    private Metadata metadata;
    private DesktopStore? store;

    [SupportedOSPlatform("windows")]
    public DesktopStorageLifecycle(string root, NativeProfile profile, DpapiVault vault)
        : this(root, profile, vault.DesktopCacheKeys()) { }

    internal DesktopStorageLifecycle(string root, NativeProfile profile, IDesktopCacheVault vault)
    {
        this.root = Path.Combine(root, "DesktopCache");
        this.profile = profile;
        this.vault = vault;
        string dir = Path.Combine(root, "DesktopStorage");
        LocalFiles.EnsureDirectory(dir);
        metadataFile = Path.Combine(dir, $"{Guid.Parse(profile.Id):D}-{Guid.Parse(profile.CredentialRef):D}.json");
        if (File.Exists(metadataFile))
        {
            LocalFiles.RefuseReparsePoint(metadataFile);
            metadata = JsonSerializer.Deserialize<Metadata>(File.ReadAllBytes(metadataFile)) ?? throw new InvalidDataException("Invalid storage preferences.");
        }
        else metadata = new(null, null, null);
    }

    internal static bool DefaultEnabled(string transport, string? service) =>
        transport == "local" && !string.IsNullOrEmpty(service);

    public bool Enabled => metadata.Choice ?? DefaultEnabled(profile.Transport, metadata.Service);

    private void Save(Metadata next)
    {
        LocalFiles.Write(metadataFile, JsonSerializer.SerializeToUtf8Bytes(next), overwrite: true);
        metadata = next;
    }

    private DesktopCacheBinding Bind(string device) =>
        new(Guid.Parse(profile.Id), Guid.Parse(profile.CredentialRef), device, "operator");

    private async Task<T> Run<T>(Func<T> action)
    {
        await writer.WaitAsync().ConfigureAwait(false);
        try { return await Task.Run(action).ConfigureAwait(false); }
        finally { writer.Release(); }
    }

    public Task SetEnabledAsync(bool enabled) => Run(() =>
    {
        Save(metadata with { Choice = enabled });
        if (!enabled) Purge();
        return true;
    });

    // Managed onboarding is the only source of this association.
    internal Task RecordManagedServiceAsync(string service) => Run(() =>
    {
        if (DefaultEnabled(profile.Transport, service)) Save(metadata with { Service = service });
        return true;
    });

    private void Purge()
    {
        store?.Dispose();
        store = null;
        if (metadata.Device is { } device)
        {
            DesktopStore.Purge(root, Bind(device), vault, DesktopCachePurge.Removal);
            Save(metadata with { Device = null });
        }
    }

    private DesktopStore OpenStore(string device, bool authenticated = true)
    {
        if (!Enabled) throw new InvalidOperationException("Offline storage is disabled.");
        if (metadata.Device != device)
        {
            if (!authenticated) throw new InvalidOperationException("No authenticated cache binding.");
            Purge();
            Save(metadata with { Device = device });
        }
        var binding = Bind(device);
        return store ??= DesktopStore.Open(root, binding, authenticated ? binding : null, true, vault);
    }

    private DesktopOutbox Open(string device, bool authenticated = true) =>
        new(OpenStore(device, authenticated), Bind(device));

    internal Task<(string? Device, JsonElement Sessions, IReadOnlyList<OutboxItem> Rows)> ReadSavedAsync() => Run<(string?, JsonElement, IReadOnlyList<OutboxItem>)>(() =>
    {
        if (!Enabled || metadata.Device is not { } device)
            return (null, default, (IReadOnlyList<OutboxItem>)Array.Empty<OutboxItem>());
        _ = OpenStore(device, authenticated: false);
        return (device, Snapshot(device, DesktopSnapshotKind.Sessions, ""), Rows(Bind(device)));
    });

    internal Task<JsonElement> ReadSavedHistoryAsync(string device, string session) => Run(() =>
    {
        _ = OpenStore(device, authenticated: false);
        return Snapshot(device, DesktopSnapshotKind.History, session);
    });

    internal string? PendingDevice => Enabled ? metadata.Device : null;

    internal Task<JsonElement> ReadEditorSnapshotAsync(DesktopSnapshotKind kind) => Run(() =>
    {
        if (!Enabled || metadata.Device is not { } device) return default;
        _ = OpenStore(device, authenticated: false);
        return Snapshot(device, kind, "").At("projection");
    });

    private JsonElement Snapshot(string device, DesktopSnapshotKind kind, string lookup)
    {
        var body = store!.Snapshot(Bind(device), kind, lookup, false, true, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds());
        return body is null ? default : JsonSerializer.Deserialize<JsonElement>(body);
    }

    internal Task SaveProjectionAsync(string device, DesktopSnapshotKind kind, string lookup, JsonElement projection,
        CancellationToken cancel) => Run(() =>
    {
        cancel.ThrowIfCancellationRequested();
        if (!Enabled) return false;
        if (kind == DesktopSnapshotKind.History && projection.ValueKind == JsonValueKind.Undefined)
            OpenStore(device).RemoveHistory(Bind(device), lookup);
        else
            OpenStore(device).Snapshot(Bind(device), kind, lookup, false, true, DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
                JsonSerializer.Serialize(new { source = lookup, projection }));
        return true;
    });

    internal Task RevokeCacheAsync() => Run(() => { Purge(); return true; });

    internal Task<IReadOnlyList<OutboxItem>> EnqueueAsync(string device, string session, string text, bool authenticated = true, string? agent = null) => Run(() =>
    {
        Open(device, authenticated).Enqueue(session, text, agent, true);
        return Rows(Bind(device));
    });

    // Local operations reopen only a previously authenticated namespace.
    internal Task<T> UsePendingEditsAsync<T>(string device, Func<DesktopPendingEdits, T> action) => Run(() =>
        action(new DesktopPendingEdits(OpenStore(device, authenticated: false), Bind(device))));

    internal Task<DesktopPendingEdits.Edit> StageTaskEditAsync(IOperatorConnection owner,
        Func<DesktopPendingEdits, DesktopPendingEdits.Edit> save) => Run(() =>
    {
        if (owner.PairedDeviceId is not { } device || owner.Completion.IsCompleted ||
            !TasksContract.Allows(owner, TasksContract.Edit, "tasks.update"))
            throw new InvalidOperationException("No current authenticated task edit binding.");
        return save(new DesktopPendingEdits(OpenStore(device), Bind(device)));
    });

    internal Task<DesktopPendingEdits.Outcome> SubmitPendingEditAsync(IOperatorConnection owner,
        DesktopPendingEdits.Edit reviewed, long now, CancellationToken cancel) =>
        UsePendingRPCAsync(owner, (edits, rpc) => edits.Submit(reviewed, now, rpc), cancel);

    internal Task<DesktopPendingEdits.Outcome> ReconcilePendingEditAsync(IOperatorConnection owner,
        DesktopPendingEdits.Target target, long now, CancellationToken cancel) =>
        UsePendingRPCAsync(owner, (edits, rpc) => edits.Reconcile(target, now, rpc), cancel);

    internal Task<IReadOnlyList<DesktopPendingEdits.Edit>> ReviewPendingEditsAsync(IOperatorConnection owner, CancellationToken cancel) =>
        UsePendingRPCAsync(owner, (edits, rpc) => edits.ReviewOnConnect(DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), rpc), cancel);

    private Task<T> UsePendingRPCAsync<T>(IOperatorConnection owner,
        Func<DesktopPendingEdits, DesktopPendingEdits.Rpc, T> action, CancellationToken cancel) => Run(() =>
    {
        cancel.ThrowIfCancellationRequested();
        if (owner.PairedDeviceId is not { } device || metadata.Device != device || owner.Completion.IsCompleted)
            throw new InvalidOperationException("No current authenticated cache binding.");
        return action(new DesktopPendingEdits(OpenStore(device, authenticated: false), Bind(device)),
            (method, parameters) => (method switch
            {
                "config.desktopSchema" => SettingsContract.CallAsync(owner, SettingsOperation.Schema, parameters, cancel),
                "config.desktopGet" => SettingsContract.CallAsync(owner, SettingsOperation.Read, parameters, cancel),
                "config.desktopPatch" => SettingsContract.CallAsync(owner, SettingsOperation.Patch, parameters, cancel),
                "tasks.get" => TasksContract.Call(owner, TasksContract.Read, method, parameters, cancel),
                "tasks.update" => TasksContract.Call(owner, TasksContract.Edit, method, parameters, cancel),
                _ => throw new GatewayException("unsupported")
            }).GetAwaiter().GetResult());
    });

    private IReadOnlyList<OutboxItem> Rows(DesktopCacheBinding binding) => store!.OutboxRows(binding).Select(row =>
    {
        var queued = row.State == DesktopOutbox.State.Queued;
        var unresolved = row.State is DesktopOutbox.State.Ambiguous or DesktopOutbox.State.Failed;
        return new OutboxItem(row.Id, row.Session,
            JsonNode.Parse(row.Body)?["text"]?.GetValue<string>() ?? "",
            row.State == DesktopOutbox.State.Ambiguous ? "Delivery unconfirmed" : row.State.ToString(),
            queued, queued || unresolved, unresolved);
    }).ToArray();

    internal Task<(OutboxActionResult Result, IReadOnlyList<OutboxItem> Rows)> ActAsync(
        string device, string session, string id, OutboxRowAction action, string? text) => Run(() =>
    {
        if (!Enabled || metadata.Device != device)
            return (new OutboxActionResult(false), (IReadOnlyList<OutboxItem>)Array.Empty<OutboxItem>());
        _ = Open(device, authenticated: false);
        var binding = Bind(device);
        var result = action switch
        {
            OutboxRowAction.Edit => new OutboxActionResult(store!.EditQueuedOutbox(binding, session, id, text ?? "",
                DateTimeOffset.UtcNow.ToUnixTimeMilliseconds())),
            OutboxRowAction.Dismiss => new OutboxActionResult(store!.DismissOutbox(binding, session, id)),
            OutboxRowAction.CopyToDraft => store!.CopyOutboxDraft(binding, session, id) is { } draft
                ? new OutboxActionResult(true, draft) : new OutboxActionResult(false),
            _ => new OutboxActionResult(false)
        };
        return (result, Rows(binding));
    });

    internal Task<IReadOnlyList<OutboxItem>> DrainAsync(IOperatorConnection owner, bool reconcile, CancellationToken cancel, Func<bool>? maySend = null) => Run(() =>
    {
        cancel.ThrowIfCancellationRequested();
        if (!Enabled || owner.PairedDeviceId is not { } device) return (IReadOnlyList<OutboxItem>)Array.Empty<OutboxItem>();
        var outbox = Open(device);
        var binding = Bind(device);
        var idle = new HashSet<string>(StringComparer.Ordinal);
        foreach (var session in store!.OutboxTrackedSessions(binding))
        {
            try
            {
                var history = owner.CallAsync("chat.history", new { sessionKey = session }, cancel).GetAwaiter().GetResult();
                if (history.String("cachePolicy") != "allowed" || history.String("sessionKey") != session) continue;
                if (history.At("inFlightRun").ValueKind != JsonValueKind.Object) idle.Add(session);
                if (history.At("messages") is { ValueKind: JsonValueKind.Array } messages)
                    store.ReconcileOutboxTranscript(binding, session, messages.EnumerateArray()
                        .Where(row => row.String("role") == "user").Select(row => row.String("clientMessageId"))
                        .OfType<string>(), DateTimeOffset.UtcNow.ToUnixTimeMilliseconds());
            }
            catch (GatewayException) { /* No authoritative idle snapshot for this session. */ }
        }
        outbox.Drain(binding, idle, reconcile, (method, parameters) =>
        {
            if (cancel.IsCancellationRequested || maySend?.Invoke() == false) return new(null, FrameNotWritten: true);
            try
            {
                var reply = owner.CallAsync(method, parameters, cancel).GetAwaiter().GetResult();
                return new(reply.ValueKind == JsonValueKind.Object ? JsonNode.Parse(reply.GetRawText()) as JsonObject : null);
            }
            catch (GatewayException e) when (e.IsRpcRejection) { return new(null, RpcErrorCode: e.Code); }
            catch (Exception e) when (e is GatewayException or IOException or OperationCanceledException) { return new(null); }
        });
        return Rows(binding);
    });

    internal Task CloseAsync() => Run(() => { store?.Dispose(); store = null; return true; });
}
