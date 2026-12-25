using System.Text.Json;
using System.Threading.Channels;
using Metiq.App.Gateway;
using Xunit;

namespace Metiq.Tests;

public sealed class CapabilitiesTests
{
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
    [InlineData(Tenancy.Badge, "users.self")]
    [InlineData(Tenancy.Roles, "users.list")]
    [InlineData(Tenancy.Roles, "users.setRole")]
    [InlineData(Tenancy.Agents, "agents.list")]
    [InlineData(Tenancy.Picker, "sessions.create")]
    public async Task FeatureMatrix(string feature, string method)
    {
        var rule = DesktopContract.Features[feature] with { MinimumDaemonBuild = "v0.1.0-alpha.11.w74" };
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

    private sealed class Fixture(ManagementGrant grant) : IOperatorConnection
    {
        public int Calls { get; private set; }
        public ManagementGrant ManagementGrant => grant;
        public bool Allows(string method) => grant.Methods.Contains(method);
        public bool SupportsEvent(string name) => false;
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
