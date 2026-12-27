using System.Text.Json;
using System.Threading.Channels;
using Metiq.App.Gateway;
using Xunit;

namespace Metiq.Tests;

public sealed class SettingsTests
{
    [Fact]
    public void DeviceAuthorizationHintRequiresStructuredSensitiveDenial()
    {
        string fingerprint = new('a', 64);
        var missingScope = new GatewayException("FORBIDDEN")
        {
            RemoteMessage = "CONTROL_ADMIN_ACL_REQUIRED",
            RemoteDetails = JsonSerializer.SerializeToElement(new { code = "METHOD_SCOPE_REQUIRED" })
        };
        Assert.Null(SettingsContract.DeviceAuthorizationHint(missingScope, fingerprint));

        var sensitiveDenial = new GatewayException("FORBIDDEN")
        {
            RemoteDetails = JsonSerializer.SerializeToElement(new { code = "CONTROL_ADMIN_ACL_REQUIRED" })
        };
        Assert.Contains(fingerprint, SettingsContract.DeviceAuthorizationHint(sensitiveDenial, fingerprint));
        Assert.Equal(SettingsContract.DeviceAuthorizationHint(sensitiveDenial, null),
            SettingsContract.DeviceAuthorizationHint(sensitiveDenial, "not a device fingerprint"));
    }

    [Fact]
    public void ConfigEventDuringEdit()
    {
        var fields = SettingsSnapshot.Schema(JsonSerializer.SerializeToElement(new
        {
            schemaVersion = 1, fields = new[] { new { path = "dm.policy", label = "DM policy", group = "DM Policy", type = "string",
                editable = true, sensitive = false, nullable = false } }
        }));
        SettingsSnapshot Snapshot(char hash, string policy) => SettingsSnapshot.Read(JsonSerializer.SerializeToElement(new
        {
            baseHash = new string(hash, 64), values = new Dictionary<string, string> { ["dm.policy"] = policy }
        }), fields);
        var draft = new SettingsDraft();
        draft.Receive(Snapshot('a', "pairing"));
        draft.Set("dm.policy", JsonSerializer.SerializeToElement("disabled"));
        draft.Receive(Snapshot('b', "allowlist"));
        Assert.True(draft.Stale);
        Assert.Equal("pairing", draft.Base!.Values["dm.policy"].GetString());
        Assert.Equal("disabled", draft.Value("dm.policy").GetString());
        Assert.Equal(["dm.policy"], draft.Overlap());
        draft.Review(new Dictionary<string, bool>());
        Assert.True(draft.Stale);
        draft.Review(new Dictionary<string, bool> { ["dm.policy"] = true });
        Assert.False(draft.Stale);
        Assert.Equal(new string('b', 64), draft.Base.Hash);
        draft.Receive(Snapshot('c', "allowlist"));
        Assert.True(draft.Stale);
        Assert.Empty(draft.Overlap());
        draft.Review(new Dictionary<string, bool>());
        Assert.Equal("disabled", draft.Value("dm.policy").GetString());
    }

    [Fact]
    public async Task DeferredRestartPausesOutbox()
    {
        var inFlight = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var paused = false;
        var steps = new List<string>();
        Task Resume() { paused = false; steps.Add("resume"); return Task.CompletedTask; }
        Task<bool> Run(Func<Task<bool>> confirm) => SettingsRestartBarrier.RunAsync(() => paused = true, () =>
        {
            Assert.True(paused);
            steps.Add("preflight");
            return confirm();
        }, () => [inFlight.Task], () =>
        {
            Assert.True(paused);
            Assert.True(inFlight.Task.IsCompletedSuccessfully);
            steps.Add("restart");
            return Task.CompletedTask;
        }, Resume, default);
        Assert.False(await Run(() => Task.FromResult(false)));
        Assert.False(paused);
        Assert.Equal(["preflight", "resume"], steps);
        steps.Clear();
        await Assert.ThrowsAsync<GatewayException>(() => Run(() => Task.FromException<bool>(new GatewayException("denied"))));
        Assert.False(paused);
        Assert.Equal(["preflight", "resume"], steps);
        steps.Clear();
        var barrier = Run(() => { steps.Add("confirm"); return Task.FromResult(true); });
        Assert.True(paused);
        Assert.False(barrier.IsCompleted);
        Assert.Equal(["preflight", "confirm"], steps);
        inFlight.SetResult();
        Assert.True(await barrier);
        Assert.Equal(["preflight", "confirm", "restart"], steps);
    }

    [Theory]
    [InlineData(SettingsOperation.Schema, "typed-settings-read", "config.desktopSchema")]
    [InlineData(SettingsOperation.Patch, "typed-settings-edit", "config.desktopPatch")]
    [InlineData(SettingsOperation.Set, "credentials", "secrets.store.set")]
    [InlineData(SettingsOperation.Restart, "deferred-restart", "gateway.restart.request")]
    public async Task FeatureMatrix(SettingsOperation operation, string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        var grant = new ManagementGrant("v0.1.0-alpha.11.w71", "operator", rule.AllScopes, rule.Methods);
        var missing = new Fake(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() }, rule.Events);
        var unscoped = new Fake(grant with { Scopes = [] }, rule.Events);
        var denied = new Fake(grant, rule.Events);
        async Task<GatewayException> Failure(Fake connection) => await Assert.ThrowsAsync<GatewayException>(async () =>
            await SettingsContract.CallAsync(connection, operation, new { }, default));
        Assert.Equal("unsupported", (await Failure(missing)).Code);
        Assert.Equal("denied", (await Failure(unscoped)).Code);
        Assert.Empty(missing.Calls);
        Assert.Empty(unscoped.Calls);
        Assert.True((await Failure(denied)).IsPermissionDenial);
        Assert.Equal([method], denied.Calls);
    }

    private sealed class Fake(ManagementGrant grant, IReadOnlyList<string> events) : IOperatorConnection
    {
        public ManagementGrant ManagementGrant => grant;
        public List<string> Calls { get; } = [];
        public bool Allows(string method) => grant.Methods.Contains(method);
        public bool SupportsEvent(string name) => events.Contains(name);
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public Task SubscribeAsync(string[] names, CancellationToken cancel) => throw new NotSupportedException();
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            Calls.Add(method);
            return Task.FromException<JsonElement>(new GatewayException("INVALID_REQUEST") { IsPermissionDenial = true });
        }
    }
}
