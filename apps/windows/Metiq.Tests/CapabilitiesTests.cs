using System.Text.Json;
using System.Threading.Channels;
using Metiq.App.Gateway;
using Xunit;

namespace Metiq.Tests;

public sealed class CapabilitiesTests
{
    [Theory]
    [InlineData("pending", "flow", true)]
    [InlineData("cancelled", "flow", false)]
    [InlineData("pending", "", false)]
    public void CancelAuthorizationTargetsOnlyPendingFlow(string state, string flow, bool expected)
    {
        var row = JsonSerializer.SerializeToElement(new { serverName = "fixture", flowState = state, flowId = flow });
        var target = Capabilities.CancelAuthorizationTarget(row);
        if (expected) Assert.Equal(("fixture", flow), target!.Value);
        else Assert.Null(target);
    }

    [Theory]
    [InlineData("https://provider.example:443/authorize?a=b", true)]
    [InlineData("https://provider.example:444/", false)]
    [InlineData("https://provider.example.evil.test/", false)]
    [InlineData("https://@provider.example/", false)]
    [InlineData("https://name:pass@provider.example/", false)]
    [InlineData("https://provider.example\\@evil.test/", false)]
    [InlineData("file:///a", false)]
    [InlineData("javascript:alert(1)", false)]
    [InlineData("http://provider.example/", false)]
    public void OAuthOrigin(string candidate, bool accepted) =>
        Assert.Equal(accepted, Capabilities.AuthorizationUrl(candidate, "https://provider.example/authorize") is not null);

    [Theory]
    [InlineData("skills-upload", "skills.upload.begin")]
    [InlineData("mcp-app-read", "mcp.app.view")]
    [InlineData("mcp-app-interactive", "mcp.app.callTool")]
    [InlineData(Tenancy.Badge, "users.self")]
    [InlineData(Tenancy.Roles, "users.list")]
    [InlineData(Tenancy.Roles, "users.setRole")]
    [InlineData(Tenancy.Agents, "agents.list")]
    [InlineData(Tenancy.Picker, "sessions.create")]
    public async Task FeatureMatrix(string feature, string method)
    {
        var rule = DesktopContract.Features[feature] with {
            MinimumDaemonBuild = "v0.1.0-alpha.11.w98", PlatformExceptions = new Dictionary<string, string>()
        };
        var grant = new ManagementGrant(rule.MinimumDaemonBuild, "operator", rule.AllScopes, rule.Methods);
        var missing = new Fixture(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() });
        var unscoped = new Fixture(grant with { Scopes = [] });
        var full = new Fixture(grant);
        async Task<string> Check(Fixture fixture) => (await Assert.ThrowsAsync<GatewayException>(
            () => Capabilities.CallAsync(fixture, rule, method, new { }, CancellationToken.None))).Code;
        Assert.Equal("unsupported", await Check(missing));
        Assert.Equal("denied", await Check(unscoped));
        Assert.Equal("denied", await Check(full));
        Assert.Equal(0, missing.Calls);
        Assert.Equal(0, unscoped.Calls);
        Assert.Equal(1, full.Calls);
    }

    [Fact]
    public void ReviewPaneHasNoWriteAction() => Assert.Equal(
        new[] { "worktrees.list", "worktrees.status", "worktrees.diff", "sessions.files.list", "sessions.files.get" },
        Enum.GetValues<ReviewRead>().Select(WorkspaceReview.Method));

    [Theory]
    [InlineData(ReviewRead.List, "worktree-list")]
    [InlineData(ReviewRead.Status, "worktree-review")]
    [InlineData(ReviewRead.Diff, "worktree-review")]
    [InlineData(ReviewRead.SessionFiles, "session-touched-files")]
    [InlineData(ReviewRead.SessionFile, "session-touched-files")]
    public async Task ReviewGate(ReviewRead read, string feature)
    {
        var rule = DesktopContract.Features[feature];
        var grant = new ManagementGrant("v0.1.0-alpha.11.w99.10", "operator", rule.AllScopes, rule.Methods);
        var missing = new Fixture(grant with { Methods = rule.Methods.Where(m => m != WorkspaceReview.Method(read)).ToArray() });
        var unscoped = new Fixture(grant with { Scopes = [] });
        var admitted = new Fixture(grant);
        async Task<string> Error(Fixture f) => (await Assert.ThrowsAsync<GatewayException>(
            () => WorkspaceReview.ReadAsync(f, read, new { }, CancellationToken.None))).Code;
        Assert.Equal("unsupported", await Error(missing));
        Assert.Equal("denied", await Error(unscoped));
        Assert.Equal("denied", await Error(admitted));
        Assert.Equal(0, missing.Calls);
        Assert.Equal(0, unscoped.Calls);
        Assert.Equal(1, admitted.Calls);
    }

    [Theory]
    [InlineData(WorktreeAction.Create, "worktrees.create")]
    [InlineData(WorktreeAction.Remove, "worktrees.remove")]
    [InlineData(WorktreeAction.Restore, "worktrees.restore")]
    [InlineData(WorktreeAction.GarbageCollect, "worktrees.gc")]
    public async Task ManageRequiresConfirmationAndGrant(WorktreeAction action, string method)
    {
        var rule = DesktopContract.Features["worktree-manage"];
        var grant = new ManagementGrant("v0.1.0-alpha.11.w99.10", "operator", rule.AllScopes, rule.Methods);
        var missing = new Fixture(grant with { Methods = rule.Methods.Where(m => m != method).ToArray() });
        var unscoped = new Fixture(grant with { Scopes = [] });
        var admitted = new Fixture(grant);
        async Task<string> Error(Fixture f, bool confirmed = true) => (await Assert.ThrowsAsync<GatewayException>(
            () => WorkspaceReview.ManageAsync(f, action, new { }, confirmed, CancellationToken.None))).Code;
        Assert.Equal("confirmation_required", await Error(admitted, false));
        Assert.Equal(0, admitted.Calls);
        Assert.Equal("unsupported", await Error(missing));
        Assert.Equal("denied", await Error(unscoped));
        Assert.Equal("denied", await Error(admitted));
        Assert.Equal(0, missing.Calls);
        Assert.Equal(0, unscoped.Calls);
        Assert.Equal(1, admitted.Calls);
    }

    [Theory]
    [InlineData("mcp-app-read", "mcp.app.view")]
    [InlineData("mcp-app-interactive", "mcp.app.callTool")]
    public void McpAppQualifiedGrantEnablesControl(string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        Assert.NotNull(rule.MinimumDaemonBuild);
        Assert.Equal("qualified", rule.Status);
        Assert.False(rule.PlatformExceptions.ContainsKey("windows"));
        var fixture = new Fixture(new(rule.MinimumDaemonBuild, "operator", rule.AllScopes, rule.Methods));
        Assert.Equal(ManagementAvailability.Available, Capabilities.Availability(fixture, feature, method));
        Assert.Equal(0, fixture.Calls);
    }

    private sealed class Fixture(ManagementGrant grant) : IOperatorConnection
    {
        public int Calls { get; private set; }
        public ManagementGrant ManagementGrant => grant;
        public bool Allows(string method) => grant.Methods.Contains(method);
        public bool SupportsEvent(string name) => name == DesktopContract.Event.Event_mcp_app_viewCreated;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            Calls++;
            return Task.FromException<JsonElement>(new GatewayException("INVALID_REQUEST") { IsPermissionDenial = true });
        }
        public Task SubscribeAsync(string[] names, CancellationToken cancel) => throw new NotSupportedException();
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
    }
}
