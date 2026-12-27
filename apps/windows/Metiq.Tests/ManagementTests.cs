using System.Text.Json;
using System.Threading.Channels;
using Metiq.App.Gateway;
using Xunit;

namespace Metiq.Tests;

public sealed class ManagementTests
{
    [Theory]
    [InlineData("v0.9.0", ManagementAvailability.Unavailable)]
    [InlineData("v1.1.0", ManagementAvailability.Available)]
    public void InstallerVersionSkew(string daemonVersion, ManagementAvailability expected)
    {
        var rule = Management.Rule(ManagementOperation.Health) with { MinimumDaemonBuild = "v1.0.0" };
        var connection = new Fake(new ManagementGrant(daemonVersion, "operator", rule.AllScopes, rule.Methods), rule.Events);
        Assert.Equal(expected, Management.Availability(connection, "health", rule));
    }

    // Phase-7 bindings; expand the method cases from the generated contract.
    public static IEnumerable<object[]> G7Methods() => new[] {
        "typed-settings-read", "typed-settings-edit", "credentials", "deferred-restart",
        "channels-read", "channels-live-status", "device-management", "node-management",
        "plugins-read", "plugins-edit", "skills-read", "skills-edit", "skills-upload", "mcp-read", "mcp-edit", "mcp-oauth",
        "agents-read", "user-badge", "user-roles", "agent-session-picker",
        "task-read", "task-actions", "task-edit", "plan-read", "board-read", "task-suggestions", "subagent-read", "subagent-controls",
        "routine-read", "routine-run", "artifact-library", "daemon-health", "usage", "doctor",
        "approvals-read", "approvals-decide",
    }.SelectMany(id => DesktopContract.Features[id].Methods.Select(method => new object[] { id, method }));

    [Theory]
    [MemberData(nameof(G7Methods))]
    public async Task G7FeatureMatrix(string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        Assert.NotNull(rule.MinimumDaemonBuild);
        var grant = new ManagementGrant(rule.MinimumDaemonBuild, "operator", rule.AllScopes, rule.Methods);
        var missing = new Fake(grant with { Methods = rule.Methods.Where(name => name != method).ToArray() }, rule.Events);
        var unscoped = new Fake(grant with { Scopes = [] }, rule.Events);
        var admitted = new Fake(grant, rule.Events);
        async Task<string> Failure(Fake owner) => (await Assert.ThrowsAsync<GatewayException>(
            () => Capabilities.CallAsync(owner, rule, method, new { }, CancellationToken.None))).Code;
        Assert.Equal("unsupported", await Failure(missing));
        Assert.Equal("denied", await Failure(unscoped));
        Assert.Empty(missing.Calls);
        Assert.Empty(unscoped.Calls);
        Assert.Equal("denied", await Failure(admitted));
        Assert.Equal([method], admitted.Calls);
    }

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
        var grant = new ManagementGrant(rule.MinimumDaemonBuild ?? "v0.1.0-alpha.11", "operator", rule.AllScopes, rule.Methods);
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

    [Fact]
    public async Task NativeDescriptorUsesGrantedBoardActionAndDisplaysBinding()
    {
        JsonElement Widget(string state) => JsonSerializer.SerializeToElement(new { grantState = state,
            viewTicket = "board-ticket", nativeDescriptor = new { actionVerbs = new[] { "dash.advance" } } });
        Assert.Null(NativeBoardContract.ActionParameters(Widget("pending"), "dash.advance"));
        Assert.Null(NativeBoardContract.ActionParameters(Widget("granted"), "dash.other"));
        var parameters = NativeBoardContract.ActionParameters(Widget("granted"), "dash.advance");
        Assert.NotNull(parameters);
        var owner = new Fake(new ManagementGrant("v0.1.0-alpha.11.w75n1", "operator", ["operator.write"], ["board.action"]), [])
            { Reply = (_, payload) => {
                var json = JsonSerializer.SerializeToElement(payload);
                Assert.Equal("board-ticket", json.String("ticket"));
                Assert.Equal("dash.advance", json.String("action"));
                return JsonSerializer.SerializeToElement(new { result = 42 });
            } };
        var response = await TasksContract.Call(owner, TasksContract.BoardAction, "board.action", parameters, CancellationToken.None);
        Assert.Equal(["board.action"], owner.Calls);
        Assert.Equal("42", NativeBoardContract.BindingText(response));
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
    [InlineData("board-native-data", "board.data.read")]
    [InlineData("board-native-action", "board.action")]
    [InlineData("board-native-grant", "board.widget.grant")]
    [InlineData("task-suggestions", "taskSuggestions.list")]
    [InlineData("task-suggestions", "taskSuggestions.accept")]
    [InlineData("task-suggestions", "taskSuggestions.dismiss")]
    [InlineData("subagent-read", "subagents.list")]
    [InlineData("subagent-controls", "subagents.steer")]
    [InlineData("subagent-controls", "subagents.stop")]
    public async Task TaskFeatureMatrix(string feature, string method)
    {
        var rule = DesktopContract.Features[feature];
        var grant = new ManagementGrant(rule.MinimumDaemonBuild ?? "v0.1.0-alpha.11", "operator", rule.AllScopes, rule.Methods);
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
        var grant = new ManagementGrant(rule.MinimumDaemonBuild ?? "v0.1.0-alpha.11", "operator", rule.AllScopes, rule.Methods);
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

    [Theory]
    [InlineData("resolved", long.MaxValue)]
    [InlineData("pending", 1L)]
    public async Task StaleApprovalCannotDecide(string status, long expiresAtMs)
    {
        var read = DesktopContract.Features["approvals-read"];
        var write = DesktopContract.Features["approvals-decide"];
        var owner = new Fake(new ManagementGrant(read.MinimumDaemonBuild, "operator", read.AllScopes.Concat(write.AllScopes).ToArray(),
            read.Methods.Concat(write.Methods).ToArray()), read.Events);
        owner.Approvals = JsonSerializer.SerializeToElement(new[] {
            new { id = "fixture", status = "pending", expiresAtMs = long.MaxValue, allowedDecisions = new[] { "deny" } }
        });
        var old = Assert.Single(await DesktopInbox.ReadAsync(owner, InboxKind.Execution, CancellationToken.None));
        owner.Approvals = JsonSerializer.SerializeToElement(new[] { new { id = old.Id, status, expiresAtMs } });
        Assert.Empty(await DesktopInbox.ReadAsync(owner, InboxKind.Execution, CancellationToken.None));
        var error = await Assert.ThrowsAsync<GatewayException>(() =>
            DesktopInbox.ResolveAsync(owner, old, "deny", null, () => true, CancellationToken.None));
        Assert.Equal("closed", error.Code);
        Assert.Equal(Enumerable.Repeat("exec.approval.list", 3), owner.Calls);
    }

    private sealed class Fake(ManagementGrant grant, IReadOnlyList<string> events) : IOperatorConnection
    {
        public ManagementGrant ManagementGrant => grant;
        public List<string> Calls { get; } = [];
        public JsonElement? Approvals { get; set; }
        public Func<string, object?, JsonElement>? Reply { get; init; }
        public bool Allows(string method) => grant.Methods.Contains(method);
        public bool SupportsEvent(string name) => events.Contains(name);
        public ChannelReader<GatewayEvent> Events => throw new NotSupportedException();
        public Task<string> Completion => throw new NotSupportedException();
        public Task SubscribeAsync(string[] names, CancellationToken cancel) => throw new NotSupportedException();
        public ValueTask DisposeAsync() => ValueTask.CompletedTask;
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            Calls.Add(method);
            if (Reply is not null) return Task.FromResult(Reply(method, parameters));
            if (method == "exec.approval.list" && Approvals is { } rows) return Task.FromResult(rows);
            return Task.FromException<JsonElement>(new GatewayException("INVALID_REQUEST") { IsPermissionDenial = true });
        }
    }
}
