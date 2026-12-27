using System.Text.Json;
using Metiq.App.Gateway;

namespace Metiq;

internal static class SettingsRestartBarrier
{
    internal static async Task<bool> RunAsync(Action pause, Func<Task<bool>> preflightAndConfirm,
        Func<IEnumerable<Task>> draining, Func<Task> request, Func<Task> resume, CancellationToken cancel)
    {
        pause();
        bool dispatching = false;
        try
        {
            if (!await preflightAndConfirm()) return false;
            try { await Task.WhenAll(draining()); }
            catch { /* All admitted work has settled, including failed operations. */ }
            cancel.ThrowIfCancellationRequested();
            dispatching = true;
            await request();
            return true;
        }
        finally { if (!dispatching) await resume(); }
    }
}

public enum SettingsOperation { Schema, Read, Patch, List, Set, Clear, Associate, Preflight, Restart }

public static class SettingsContract
{
    public static string? DeviceAuthorizationHint(GatewayException error, string? pairedDeviceId)
    {
        if (!error.RequiresDeviceAuthorization) return null;
        return pairedDeviceId is { Length: 64 } && pairedDeviceId.All(char.IsAsciiHexDigit)
            ? $"Ask the daemon administrator to authorize this action for Gateway Device Key {pairedDeviceId}."
            : "Ask the daemon administrator to authorize this action for the paired device.";
    }

    private static (string Feature, string Method) Binding(SettingsOperation operation) => operation switch
    {
        SettingsOperation.Schema => (DesktopContract.Feature.Feature_typed_settings_read, DesktopContract.Method.Method_config_desktopSchema),
        SettingsOperation.Read => (DesktopContract.Feature.Feature_typed_settings_read, DesktopContract.Method.Method_config_desktopGet),
        SettingsOperation.Patch => (DesktopContract.Feature.Feature_typed_settings_edit, DesktopContract.Method.Method_config_desktopPatch),
        SettingsOperation.List => (DesktopContract.Feature.Feature_credentials, DesktopContract.Method.Method_secrets_store_list),
        SettingsOperation.Set => (DesktopContract.Feature.Feature_credentials, DesktopContract.Method.Method_secrets_store_set),
        SettingsOperation.Clear => (DesktopContract.Feature.Feature_credentials, DesktopContract.Method.Method_secrets_store_delete),
        SettingsOperation.Associate => (DesktopContract.Feature.Feature_credentials, DesktopContract.Method.Method_config_desktopSetCredential),
        SettingsOperation.Preflight => (DesktopContract.Feature.Feature_deferred_restart, DesktopContract.Method.Method_gateway_restart_preflight),
        SettingsOperation.Restart => (DesktopContract.Feature.Feature_deferred_restart, DesktopContract.Method.Method_gateway_restart_request),
        _ => throw new ArgumentOutOfRangeException(nameof(operation))
    };

    public static ManagementAvailability Availability(IOperatorConnection? connection, SettingsOperation operation) =>
        Management.Availability(connection, Binding(operation).Method, DesktopContract.Features[Binding(operation).Feature]);

    internal static IEnumerable<string> Events(IOperatorConnection connection) =>
        Availability(connection, SettingsOperation.Read) == ManagementAvailability.Available
            ? DesktopContract.Features[Binding(SettingsOperation.Read).Feature].Events : [];

    public static Task<JsonElement> CallAsync(IOperatorConnection connection, SettingsOperation operation, object parameters, CancellationToken cancel)
    {
        switch (Availability(connection, operation))
        {
            case ManagementAvailability.Unavailable: throw new GatewayException("unsupported");
            case ManagementAvailability.Denied: throw new GatewayException("denied");
        }
        return connection.CallAsync(Binding(operation).Method, parameters, cancel);
    }

    public static bool ConfigConflict(GatewayException error) => error.Code == "INVALID_REQUEST" && error.RemoteDetails is { } details && details.String("resource") == "config";
}

public sealed record SettingsField(string Path, string Label, string Group, string Type, bool Editable,
    bool Sensitive, bool Nullable, IReadOnlyList<string> Choices);

public sealed record SettingsSnapshot(string Hash, Dictionary<string, JsonElement> Values)
{
    public static SettingsField[] Schema(JsonElement payload)
    {
        if (payload.At("schemaVersion").GetInt32() != 1) throw new GatewayException("protocol");
        var seen = new HashSet<string>(StringComparer.Ordinal);
        return payload.At("fields").EnumerateArray().Select(row =>
        {
            string Require(string key) => row.String(key) is { Length: > 0 } v ? v : throw new GatewayException("protocol");
            var path = Require("path");
            if (!seen.Add(path)) throw new GatewayException("protocol");
            return new SettingsField(path, Require("label"), Require("group"), Require("type"),
                row.At("editable").GetBoolean(), row.At("sensitive").GetBoolean(), row.At("nullable").GetBoolean(),
                row.At("enum") is { ValueKind: JsonValueKind.Array } choices ? choices.Strings() : []);
        }).ToArray();
    }

    public static SettingsSnapshot Read(JsonElement payload, IEnumerable<SettingsField> fields)
    {
        var hash = payload.String("baseHash");
        if (hash?.Length != 64 || payload.At("values").ValueKind != JsonValueKind.Object) throw new GatewayException("protocol");
        var values = payload.At("values");
        return new(hash, fields.ToDictionary(f => f.Path, f => f.Sensitive
            ? JsonSerializer.SerializeToElement(values.At(f.Path).At("present").ValueKind == JsonValueKind.True)
            : values.At(f.Path) is { ValueKind: not JsonValueKind.Undefined } v ? v : JsonSerializer.SerializeToElement<object?>(null)));
    }
}

public sealed class SettingsDraft
{
    public SettingsSnapshot? Base { get; private set; }
    public SettingsSnapshot? Fresh { get; private set; }
    public Dictionary<string, JsonElement> Changes { get; } = new(StringComparer.Ordinal);
    public bool Stale { get; set; }
    private static bool Equal(JsonElement a, JsonElement b) => a.ValueKind == b.ValueKind &&
        (a.ValueKind == JsonValueKind.Undefined || JsonElement.DeepEquals(a, b));
    public string[] Overlap() => Changes.Keys.Where(path => !Equal(Fresh!.Values.GetValueOrDefault(path), Base!.Values.GetValueOrDefault(path))).ToArray();
    public JsonElement Value(string path) => Changes.TryGetValue(path, out var change) ? change : Base?.Values.GetValueOrDefault(path) ?? default;
    public void Set(string path, JsonElement value)
    {
        if (Equal(Base?.Values.GetValueOrDefault(path) ?? default, value)) Changes.Remove(path);
        else Changes[path] = value;
    }
    public void Receive(SettingsSnapshot snapshot)
    {
        if (Changes.Count == 0) { Base = snapshot; Fresh = null; Stale = false; }
        else { Fresh = snapshot; Stale = true; }
    }
    public void Review(IReadOnlyDictionary<string, bool> choices)
    {
        if (Fresh is null) return;
        var overlap = Overlap();
        if (overlap.Any(path => !choices.ContainsKey(path))) return;
        foreach (var path in overlap.Where(path => !choices[path])) Changes.Remove(path);
        Base = Fresh;
        Fresh = null;
        Stale = false;
    }
}
