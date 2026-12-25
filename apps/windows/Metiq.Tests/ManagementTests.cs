using System.Text.Json;
using System.Threading.Channels;
using Metiq.App.Gateway;
using Xunit;

namespace Metiq.Tests;

public sealed class ManagementTests
{
    [Theory]
    [InlineData(ManagementOperation.Jobs, "cron.list")]
    [InlineData(ManagementOperation.Run, "cron.run")]
    [InlineData(ManagementOperation.Artifacts, "artifacts.list")]
    [InlineData(ManagementOperation.Health, "health")]
    [InlineData(ManagementOperation.Usage, "usage.status")]
    [InlineData(ManagementOperation.Doctor, "diagnostics.doctor")]
    public async Task FeatureMatrix(ManagementOperation operation, string method)
    {
        var rule = Management.Rule(operation) with { MinimumDaemonBuild = "v0.1.0-alpha.11" };
        var grant = new ManagementGrant(rule.MinimumDaemonBuild, "operator", rule.AllScopes, rule.Methods);
        var missingMethod = new Fake(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() }, rule.Events);
        var missingScope = new Fake(grant with { Scopes = [] }, rule.Events);
        var serverDenied = new Fake(grant, rule.Events);
        async Task<string> Failure(Fake connection) => (await Assert.ThrowsAsync<GatewayException>(
            () => Management.ReadAsync(connection, operation, "fixture-job", rule, CancellationToken.None))).Code;
        Assert.Equal("unsupported", await Failure(missingMethod));
        Assert.Equal("denied", await Failure(missingScope));
        Assert.Empty(missingMethod.Calls);
        Assert.Empty(missingScope.Calls);
        var rejection = await Assert.ThrowsAsync<GatewayException>(
            () => Management.ReadAsync(serverDenied, operation, "fixture-job", rule, CancellationToken.None));
        Assert.Equal("The daemon denied access.", Management.ErrorText(rejection));
        Assert.Equal([method], serverDenied.Calls);
    }

    [Theory]
    [InlineData("targeted-steering", "sessions.steerActive")]
    [InlineData("session-controls", "sessions.patch")]
    [InlineData("attachments", "agent")]
    [InlineData("plugin-approvals", "plugin.approval.resolve")]
    [InlineData("operator-input", "operator.input.resolve")]
    public async Task WorkspaceFeatureMatrix(string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        var grant = new ManagementGrant(rule.MinimumDaemonBuild!, "operator", rule.AllScopes, rule.Methods);
        var missing = new Fake(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() }, rule.Events);
        var unscoped = new Fake(grant with { Scopes = [] }, rule.Events);
        Assert.Equal(ManagementAvailability.Unavailable, Management.Availability(missing, method, rule));
        Assert.Equal(ManagementAvailability.Denied, Management.Availability(unscoped, method, rule));
        Assert.Empty(missing.Calls);
        Assert.Empty(unscoped.Calls);
        var admitted = new Fake(grant, rule.Events);
        Assert.Equal(ManagementAvailability.Available, Management.Availability(admitted, method, rule));
        var denial = await Assert.ThrowsAsync<GatewayException>(() => admitted.CallAsync(method, new { }, CancellationToken.None));
        Assert.Equal("The daemon denied access.", Management.ErrorText(denial));
        Assert.Equal([method], admitted.Calls);
    }

    [Theory]
    [InlineData("task-read", "tasks.list")]
    [InlineData("task-read", "tasks.get")]
    [InlineData("task-actions", "tasks.create")]
    [InlineData("task-actions", "tasks.cancel")]
    [InlineData("task-actions", "tasks.resume")]
    [InlineData("task-edit", "tasks.update")]
    [InlineData("plan-read", "plans.get")]
    [InlineData("board-read", "board.get")]
    [InlineData("task-suggestions", "taskSuggestions.list")]
    [InlineData("task-suggestions", "taskSuggestions.accept")]
    [InlineData("task-suggestions", "taskSuggestions.dismiss")]
    [InlineData("subagent-read", "subagents.list")]
    [InlineData("subagent-controls", "subagents.steer")]
    [InlineData("subagent-controls", "subagents.stop")]
    public async Task TaskFeatureMatrix(string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        var grant = new ManagementGrant(rule.MinimumDaemonBuild!, "operator", rule.AllScopes, rule.Methods);
        var missing = new Fake(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() }, rule.Events);
        var unscoped = new Fake(grant with { Scopes = [] }, rule.Events);
        var admitted = new Fake(grant, rule.Events);
        async Task<string> Failure(Fake owner) => (await Assert.ThrowsAsync<GatewayException>(
            () => TasksContract.Call(owner, feature, method, new { }, CancellationToken.None))).Code;
        Assert.Equal("unsupported", await Failure(missing));
        Assert.Equal("denied", await Failure(unscoped));
        Assert.Empty(missing.Calls);
        Assert.Empty(unscoped.Calls);
        Assert.Equal("denied", await Failure(admitted));
        Assert.Equal([method], admitted.Calls);
    }

    [Theory]
    [InlineData(ManagementOperation.Jobs, "wire", "cron.list", "", null, "0 0 * * * (disabled)")]
    [InlineData(ManagementOperation.History, "management", "cron.runs", "fixture-manual", null, "ok")]
    [InlineData(ManagementOperation.Artifacts, "handlers", "artifacts.list", "fixture.txt", null, "fixture.txt")]
    [InlineData(ManagementOperation.Artifact, "handlers", "artifacts.get", "fixture.txt", "art_c51d9cab89aec430d3274a51bbb930e1", "fixture.txt")]
    [InlineData(ManagementOperation.Health, "wire", "health", "", null, "Healthy")]
    [InlineData(ManagementOperation.Status, "wire", "status", "", null, "0 s")]
    [InlineData(ManagementOperation.Usage, "wire", "usage.status", "", null, "30")]
    public void W11Projection(ManagementOperation operation, string file, string method, string marker, string? id, string expected)
    {
        var lines = File.ReadAllLines(Path.Combine(AppContext.BaseDirectory, "w11", $"{file}.jsonl"));
        for (int i = 0; i + 1 < lines.Length; i++)
        {
            using var request = JsonDocument.Parse(lines[i]);
            if (request.RootElement.String("method") != method || !lines[i + 1].Contains(marker)) continue;
            using var reply = JsonDocument.Parse(lines[i + 1]);
            if (reply.RootElement.String("id") != request.RootElement.String("id") ||
                !reply.RootElement.TryGetProperty("payload", out var payload)) continue;
            Assert.Equal(expected, Management.Project(operation, payload, id).Fields[0].Text);
            return;
        }
        Assert.Fail($"Missing W1.1 reply: {method}");
    }

    [Fact]
    public void FinishedSteeringReceiptDoesNotAcceptTheDraft()
    {
        using var reply = JsonDocument.Parse("""{"inputId":"send","runId":"old","status":"rejected","reason":"stale_run","receiptPersisted":false}""");
        Assert.False(DaemonContext.SteeringReceipt(reply.RootElement, "old", "send"));
        Assert.Throws<GatewayException>(() => DaemonContext.SteeringReceipt(reply.RootElement, "successor", "send"));
    }

    [Fact]
    public void ReasoningDropsUncorrelatedAndTerminalDeltas()
    {
        var rows = new ReasoningCards();
        JsonElement Delta(string run, string text = "detail") => JsonSerializer.SerializeToElement(new { run_id = run, turn_id = "turn", text });
        JsonElement Start(string run) => JsonSerializer.SerializeToElement(new
        { sessionKey = "s", runId = run, seq = 0, state = "status", phase = "starting_model" });
        Assert.False(rows.Apply("s", Delta("r")));
        rows.ObserveChat("s", Start("r"));
        Assert.False(rows.Apply("s", Delta("wrong")));
        Assert.True(rows.Apply("s", Delta("r")));
        Assert.Equal("detail", rows.For("s")?.Text);
        Assert.True(rows.Apply("s", Delta("r", new string('x', 32768))));
        Assert.True(rows.For("s")?.Truncated);
        Assert.False(rows.Apply("s", Delta("r", "hidden gap")));
        Assert.True(rows.ObserveChat("s", Start("successor")));
        using var terminal = JsonDocument.Parse("""{"sessionKey":"s","runId":"r","seq":1,"state":"final"}""");
        Assert.False(rows.ObserveChat("s", terminal.RootElement));
        Assert.False(rows.Apply("s", Delta("r")));
        Assert.True(rows.Apply("s", Delta("successor")));
        Assert.Equal("successor", rows.For("s")?.Run);
    }

    [Fact]
    public void ToolCardsDoNotCrossTurnsOrSessionsAndKeepFirstTerminal()
    {
        var cards = new ToolCards();
        JsonElement Payload(string turn, string session) => JsonSerializer.SerializeToElement(new
        {
            turn_id = turn, session_id = session, tool_call_id = "call", tool_name = "Example", result = "done", error = "late"
        });
        Assert.True(cards.Apply("tool.start", Payload("one", "first")));
        Assert.True(cards.Apply("tool.result", Payload("one", "first")));
        Assert.False(cards.Apply("tool.error", Payload("one", "first")));
        Assert.True(cards.Apply("tool.error", Payload("two", "first")));
        Assert.True(cards.Apply("tool.progress", Payload("one", "second")));
        Assert.Equal(new[] { "Finished", "Failed" }, cards.For("first").Select(card => card.Status));
        Assert.Equal("Preparing", Assert.Single(cards.For("second")).Status);
        cards.Clear();
        Assert.Empty(cards.For("first"));
    }

    [Fact]
    public void ArtifactDownloadRequiresMatchingIdentityAndSize()
    {
        using var valid = JsonDocument.Parse("""{"artifact":{"id":"selected","sizeBytes":1},"encoding":"base64","data":"/w=="}""");
        Assert.Equal(new byte[] { 255 }, Management.ArtifactBytes(valid.RootElement, "selected"));
        Assert.Throws<GatewayException>(() => Management.ArtifactBytes(valid.RootElement, "other"));
        using var wrongSize = JsonDocument.Parse("""{"artifact":{"id":"selected","sizeBytes":2},"encoding":"base64","data":"/w=="}""");
        Assert.Throws<GatewayException>(() => Management.ArtifactBytes(wrongSize.RootElement, "selected"));
    }

    [Fact]
    public void DoctorProjection()
    {
        using var reply = JsonDocument.Parse("""{"checks":[{"id":"relays","status":"warn","message":"No relays configured."}]}""");
        Assert.Contains("Configure the daemon", Management.Project(ManagementOperation.Doctor, reply.RootElement).Fields[0].Text);
    }

    [Theory]
    [InlineData(DesktopContract.Feature.Feature_approvals_read, DesktopContract.Method.Method_exec_approval_list)]
    [InlineData(DesktopContract.Feature.Feature_sessions, DesktopContract.Method.Method_sessions_list)]
    [InlineData(DesktopContract.Feature.Feature_history, DesktopContract.Method.Method_chat_history)]
    public async Task NotificationRouteReadGate(string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        var grant = new ManagementGrant(rule.MinimumDaemonBuild!, "operator", rule.AllScopes, rule.Methods);
        var missing = new Fake(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() }, rule.Events);
        var unscoped = new Fake(grant with { Scopes = [] }, rule.Events);
        var admitted = new Fake(grant, rule.Events);
        Assert.Equal(ManagementAvailability.Unavailable, Management.Availability(missing, method, rule));
        Assert.Equal(ManagementAvailability.Denied, Management.Availability(unscoped, method, rule));
        Assert.Equal(ManagementAvailability.Available, Management.Availability(admitted, method, rule));
        Assert.Empty(missing.Calls);
        Assert.Empty(unscoped.Calls);
        var denial = await Assert.ThrowsAsync<GatewayException>(() => admitted.CallAsync(method, new { }, CancellationToken.None));
        Assert.True(denial.IsPermissionDenial);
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
