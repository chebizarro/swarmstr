using System.Runtime.Versioning;
using System.Text.Json;
using System.Threading.Channels;
using Xunit;

namespace Metiq.Tests;

public sealed class LifecycleTests
{
    private static NativeProfile Profile() => NativeProfile.Create("ws://127.0.0.1:1338/", false);
    private static TaskCompletionSource Barrier() => new(TaskCreationOptions.RunContinuationsAsynchronously);
    private static CancellationTokenSource Deadline() => new(TimeSpan.FromSeconds(10));

    [Theory]
    [InlineData("INVALID_REQUEST", "memory subscription not allowed", true, true)]
    [InlineData("UNAVAILABLE", "memory subscription unavailable", true, true)]
    [InlineData("FORBIDDEN", "unexpected memory subscription denial", true, false)]
    [InlineData("FORBIDDEN", "ordinary subscription denied", false, false)]
    public async Task OnlyKnownOptionalMemoryDenialsKeepOrdinarySubscriptions(string code, string message, bool rejectMemory, bool connects)
    {
        using var deadline = Deadline();
        var peer = new FakeConnection
        {
            ManagementGrant = new("v0.1.0-alpha.11.w76", "operator", ["operator.read"], ["memory.list"]),
            Subscribe = names => names.Contains("memory.changed") == rejectMemory ? Task.FromException(new GatewayException(code)
            {
                IsRpcRejection = true, RemoteMessage = message
            }) : Task.CompletedTask
        };
        var profile = NativeProfile.Create("ws://127.0.0.1:18789/ws", false);
        var context = new DaemonContext(profile, (_, _) => Task.FromResult<IOperatorConnection>(peer));
        var settled = new TaskCompletionSource<string>(TaskCreationOptions.RunContinuationsAsynchronously);
        context.Changed += () =>
        {
            if (context.Status is "ready" or "access denied") settled.TrySetResult(context.Status);
        };
        try
        {
            context.Start();
            Assert.Equal(connects ? "ready" : "access denied", await settled.Task.WaitAsync(deadline.Token));
            Assert.Equal(rejectMemory ? 2 : 1, peer.SubscriptionRequests.Count);
            Assert.Contains("chat", peer.SubscriptionRequests[0]);
            Assert.DoesNotContain("memory.changed", peer.SubscriptionRequests[0]);
            if (rejectMemory) Assert.Equal(new[] { "memory.changed" }, peer.SubscriptionRequests[1]);
        }
        finally { await context.StopAsync(); }
    }

    [Fact]
    public async Task SnapshotsWaitForSubscriptionAcknowledgement()
    {
        using var deadline = Deadline();
        var fake = new FakeConnection { Subscribed = Barrier(), SubscriptionAck = Barrier(),
            History = _ => Task.FromResult(JsonSerializer.SerializeToElement(new { kind = "full", sessionKey = "bound", messages = Array.Empty<object>() })) };
        var context = new DaemonContext(Profile(), (_, _) => Task.FromResult<IOperatorConnection>(fake));
        try
        {
            context.Start();
            await fake.Subscribed.Task.WaitAsync(deadline.Token);
            await context.RefreshSessionsAsync(deadline.Token);
            await context.RefreshHistoryAsync("bound");
            Assert.Equal(0, fake.SnapshotReads);
            fake.SubscriptionAck.SetResult();
            await Task.WhenAll(fake.SessionsRead.Task, fake.HistoryRead.Task).WaitAsync(deadline.Token);
        }
        finally { await context.StopAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task NoAdvertisedEventsNeverStartsLiveSnapshots()
    {
        using var deadline = Deadline();
        var fake = new FakeConnection { NoEvents = true };
        var context = new DaemonContext(Profile(), (_, _) => Task.FromResult<IOperatorConnection>(fake));
        try
        {
            context.Start();
            await fake.Closed.Task.WaitAsync(deadline.Token);
            Assert.Equal("unsupported", context.Status);
            Assert.Equal(0, fake.Subscriptions);
            Assert.Equal(0, fake.SnapshotReads);
        }
        finally { await context.StopAsync().WaitAsync(deadline.Token); }
    }

    [WindowsCacheFact]
    [SupportedOSPlatform("windows")]
    public async Task OutboxWaitsForInitialSessions()
    {
        using var deadline = Deadline();
        var profile = Profile();
        string root = Path.Combine(Path.GetTempPath(), "metiq-sessions-gate-" + Guid.NewGuid());
        var storage = new DesktopStorageLifecycle(root, profile, new DpapiVault(root));
        var sessions = new TaskCompletionSource<JsonElement>(TaskCreationOptions.RunContinuationsAsynchronously);
        var fake = new FakeConnection { PairedDeviceId = "bound-device", SessionsReply = sessions.Task,
            History = _ => Task.FromResult(JsonSerializer.SerializeToElement(new
            { kind = "full", sessionKey = "bound", cachePolicy = "allowed", messages = Array.Empty<object>() })) };
        var context = new DaemonContext(profile, (_, _) => Task.FromResult<IOperatorConnection>(fake), storage: storage);
        try
        {
            await storage.SetEnabledAsync(true);
            await storage.EnqueueAsync(fake.PairedDeviceId, "bound", "wait for reconciliation");
            context.Start();
            await fake.SessionsRead.Task.WaitAsync(deadline.Token);
            await context.RefreshOutboxAsync().WaitAsync(deadline.Token);
            Assert.False(fake.HistoryRead.Task.IsCompleted);
            Assert.False(fake.Submitted.Task.IsCompleted);
            sessions.SetResult(JsonSerializer.SerializeToElement(new
            { sessions = new[] { new { key = "bound", cachePolicy = "allowed" } } }));
            await fake.Submitted.Task.WaitAsync(deadline.Token);
            Assert.Equal("chat.submit", fake.LastSend);
        }
        finally
        {
            await context.StopAsync().WaitAsync(deadline.Token);
            Directory.Delete(root, recursive: true);
        }
    }

    [Fact]
    public async Task OutboxLegacyComposerActuallyCallsAgent()
    {
        using var deadline = Deadline();
        var fake = new FakeConnection { Legacy = true };
        var desktop = new DesktopRegistry(p => new DaemonContext(p, (_, _) => Task.FromResult<IOperatorConnection>(fake)));
        try
        {
            var context = desktop.Activate(Profile());
            var window = new WorkspaceState();
            window.Navigate(context, new(Route.Chat, "legacy"));
            Assert.True(window.CanSend);
            Assert.True(await window.SendAsync("online only", deadline.Token));
            Assert.Equal("agent", fake.LastSend);
        }
        finally { await desktop.QuitAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task AgentSwitchDoesNotRetargetDraft()
    {
        using var deadline = Deadline();
        var fake = new FakeConnection { Legacy = true, SessionAgent = "alpha" };
        var desktop = new DesktopRegistry(p => new DaemonContext(p, (_, _) => Task.FromResult<IOperatorConnection>(fake)));
        try
        {
            var context = desktop.Activate(Profile());
            var window = new WorkspaceState();
            window.Navigate(context, new(Route.Chat, "bound"));
            window.Draft = "bound draft";
            window.NewSessionAgent = "beta";
            Assert.True(await window.SendAsync(window.Draft, deadline.Token));
            Assert.Equal("alpha", fake.LastSendParams.String("agent_id"));
            Assert.Equal("bound", fake.LastSendParams.String("session_id"));
            Assert.Equal("bound draft", fake.LastSendParams.String("message"));
        }
        finally { await desktop.QuitAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task MultiDaemonLateReplyFence()
    {
        using var deadline = Deadline();
        var (first, second) = (new FakeConnection(), new FakeConnection());
        var held = new TaskCompletionSource<JsonElement>(TaskCreationOptions.RunContinuationsAsynchronously);
        first.History = _ => held.Task;
        second.History = _ => Task.FromResult(JsonSerializer.SerializeToElement(new { origin = "second", entries = Array.Empty<object>() }));
        var (a, b) = (Profile(), Profile());
        var desktop = new DesktopRegistry(p => new DaemonContext(p, (_, _) => Task.FromResult<IOperatorConnection>(p == a ? first : second)));
        try
        {
            var window = new WorkspaceState();
            var destination = new Destination(Route.Chat, "same-session");
            var context = desktop.Activate(a);
            window.Navigate(context, destination);
            window.Draft = "private draft";
            window.NewSessionAgent = "private agent";
            var previous = window.LoadHistoryAsync(deadline.Token);
            window.Navigate(desktop.Activate(b), destination);
            Assert.Empty(window.Draft);
            Assert.Null(window.NewSessionAgent);
            await window.LoadHistoryAsync(deadline.Token);
            held.SetResult(JsonSerializer.SerializeToElement(new { origin = "first", entries = Array.Empty<object>() }));
            await previous.WaitAsync(deadline.Token);
            Assert.Equal("second", window.History.String("origin"));
            Assert.Same(context, desktop.Activate(a));
            Assert.False(first.Closing.Task.IsCompleted);
        }
        finally { await desktop.QuitAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task NativeBoardEventInvalidatesBoardRead()
    {
        using var deadline = Deadline();
        var fake = new FakeConnection {
            ManagementGrant = new("v0.1.0-alpha.11.w75n1", "operator", ["operator.read"], ["board.get"])
        };
        var desktop = new DesktopRegistry(p => new DaemonContext(p, (_, _) => Task.FromResult<IOperatorConnection>(fake)));
        try
        {
            var context = desktop.Activate(Profile());
            var revision = context.TasksRevision;
            var changed = Barrier();
            context.Changed += () => { if (context.TasksRevision > revision) changed.TrySetResult(); };
            fake.Push("board.changed");
            await changed.Task.WaitAsync(deadline.Token);
            Assert.Contains("board.changed", fake.SubscribedEvents);
        }
        finally { await desktop.QuitAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task WindowCloseKeepsSubscriptions()
    {
        using var deadline = Deadline();
        var fake = new FakeConnection();
        var desktop = new DesktopRegistry(p => new DaemonContext(p, (_, _) => Task.FromResult<IOperatorConnection>(fake)));
        try
        {
            var context = desktop.Activate(Profile());
            var window = new WorkspaceState();
            window.Navigate(context, new(Route.Overview));
            window.Hide();
            Assert.True(window.Hidden);
            Assert.False(fake.Closing.Task.IsCompleted);
            Assert.Equal(1, fake.Subscriptions);
            fake.Push("exec.approval.requested");
            await fake.SecondApprovalRead.Task.WaitAsync(deadline.Token);
            Assert.Same(fake, context.Connection);
        }
        finally { await desktop.QuitAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task QuitDrainsContexts()
    {
        using var deadline = Deadline();
        var a = Profile();
        var first = new FakeConnection { Release = Barrier() };
        var second = new FakeConnection { Release = Barrier() };
        var registry = new DesktopRegistry(p => new DaemonContext(p,
            (_, _) => Task.FromResult<IOperatorConnection>(p == a ? first : second)));
        registry.Activate(a);
        registry.Activate(Profile());
        var quit = registry.QuitAsync();
        try
        {
            await Task.WhenAll(first.Closing.Task, second.Closing.Task).WaitAsync(deadline.Token);
            Assert.False(quit.IsCompleted);
            Assert.Throws<InvalidOperationException>(() => registry.Activate(a));
            first.Release.SetResult();
            await first.Closed.Task.WaitAsync(deadline.Token);
            Assert.False(quit.IsCompleted);
        }
        finally
        {
            first.Release.TrySetResult();
            second.Release.TrySetResult();
            await quit.WaitAsync(deadline.Token);
        }
        Assert.True(second.Closed.Task.IsCompletedSuccessfully);
    }

    [Fact]
    public async Task ReconnectResumesAfterNetworkEvent()
    {
        using var deadline = Deadline();
        var backoffEntered = Barrier();
        var subscribedAgain = Barrier();
        var first = new FakeConnection();
        var second = new FakeConnection { Subscribed = subscribedAgain };
        int dials = 0;
        var context = new DaemonContext(Profile(), (_, _) => Task.FromResult<IOperatorConnection>(++dials == 1 ? first : second),
            (_, cancel) =>
            {
                backoffEntered.TrySetResult();
                return Barrier().Task.WaitAsync(cancel);
            });
        try
        {
            context.Start();
            first.Lose();
            await backoffEntered.Task.WaitAsync(deadline.Token);
            Assert.Equal(1, dials);
            context.NetworkChanged();
            await subscribedAgain.Task.WaitAsync(deadline.Token);
            Assert.Equal(2, dials);
            Assert.Same(second, context.Connection);
        }
        finally { await context.StopAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task PendingReviewIsClaimedOncePerReadyConnection()
    {
        using var deadline = Deadline();
        var first = new FakeConnection();
        var second = new FakeConnection { Subscribed = Barrier(), SubscriptionAck = Barrier() };
        var firstReady = Barrier();
        var secondReady = Barrier();
        var backoffEntered = Barrier();
        int dials = 0;
        var context = new DaemonContext(Profile(), (_, _) => Task.FromResult<IOperatorConnection>(++dials == 1 ? first : second),
            (_, cancel) => { backoffEntered.TrySetResult(); return Barrier().Task.WaitAsync(cancel); });
        context.Changed += () =>
        {
            if (context.Status == "ready" && context.Connection != null)
                (context.Connection == first ? firstReady : secondReady).TrySetResult();
        };
        try
        {
            context.Start();
            await firstReady.Task.WaitAsync(deadline.Token);
            var old = context.Generation;
            Assert.False(context.ClaimPendingReview(first, old, hasRows: false));
            Assert.True(context.ClaimPendingReview(first, old, hasRows: true));
            Assert.False(context.ClaimPendingReview(first, old, hasRows: true));
            first.Lose();
            await backoffEntered.Task.WaitAsync(deadline.Token);
            Assert.False(context.ClaimPendingReview(first, old, hasRows: true));
            context.NetworkChanged();
            await second.Subscribed.Task.WaitAsync(deadline.Token);
            Assert.False(context.ClaimPendingReview(second, context.Generation, hasRows: true));
            second.SubscriptionAck.SetResult();
            await secondReady.Task.WaitAsync(deadline.Token);
            Assert.False(context.ClaimPendingReview(first, old, hasRows: true));
            Assert.True(context.ClaimPendingReview(second, context.Generation, hasRows: true));
            Assert.False(context.ClaimPendingReview(second, context.Generation, hasRows: true));
        }
        finally { await context.StopAsync().WaitAsync(deadline.Token); }
    }

    [Fact]
    public async Task PaletteDestinationsNeverWrite()
    {
        var releaseClose = Barrier();
        var fake = new FakeConnection { SessionAgent = "alpha", Release = releaseClose,
            History = _ => Task.FromResult(JsonSerializer.SerializeToElement(new
                { kind = "full", sessionKey = "bound", deltaCursor = "palette-fixture", messages = Array.Empty<object>() }))
        };
        var desktop = new DesktopRegistry(p => new DaemonContext(p, (_, _) => Task.FromResult<IOperatorConnection>(fake)));
        try
        {
            var context = desktop.Activate(Profile(), navigationOnly: true);
            var workspace = new WorkspaceState();
            foreach (var destination in Enum.GetValues<Route>().Select(route => new Destination(route))
                .Append(new(Route.Overview)).Append(new(Route.Chat, "bound")).Append(new(Route.Chat, "bound")))
            {
                workspace.Navigate(context, destination);
                Assert.Equal(destination, workspace.Destination);
            }
            await workspace.LoadHistoryAsync(CancellationToken.None);
            Assert.Equal("palette-fixture", workspace.History.GetProperty("deltaCursor").GetString());
            Assert.Equal(0, fake.EntryWrites);
        }
        finally
        {
            // A startup/read deadline is not a shutdown acknowledgement. In a cold
            // suite, synchronous schema initialization can spend that whole budget.
            var quit = desktop.QuitAsync();
            try
            {
                await Task.WhenAny(fake.Closing.Task, quit);
                Assert.True(fake.Closing.Task.IsCompletedSuccessfully);
                Assert.False(quit.IsCompleted);
            }
            finally
            {
                releaseClose.TrySetResult();
                await quit;
            }
        }
        Assert.True(fake.Closed.Task.IsCompletedSuccessfully);
    }

    [Fact]
    public async Task RespondingIndicatorTracksOnlyTheMatchingSessionUntilTerminal()
    {
        var fake = new FakeConnection
        {
            ManagementGrant = new("v0.1.0-alpha.11", "operator", ["operator.read"], ["chat.history"])
        };
        var context = new DaemonContext(Profile(), (_, _) => Task.FromResult<IOperatorConnection>(fake));
        var started = Barrier();
        var otherStarted = Barrier();
        var finished = Barrier();
        context.Changed += () =>
        {
            if (context.IsSessionResponding("bound")) started.TrySetResult();
            else if (started.Task.IsCompleted && context.Status == "ready") finished.TrySetResult();
            if (context.IsSessionResponding("other")) otherStarted.TrySetResult();
        };
        context.Start();
        try
        {
            object Edge(string session, string state) => new { sessionKey = session, runId = "run", state };
            fake.Push("chat", JsonSerializer.SerializeToElement(Edge("bound", "delta")));
            await started.Task;
            Assert.False(context.IsSessionResponding("other"));
            fake.Push("chat", JsonSerializer.SerializeToElement(Edge("other", "final")));
            fake.Push("chat", JsonSerializer.SerializeToElement(new { sessionKey = "other", runId = "other-run", state = "delta" }));
            await otherStarted.Task;
            Assert.True(context.IsSessionResponding("bound"));
            Assert.False(finished.Task.IsCompleted);
            fake.Push("chat", JsonSerializer.SerializeToElement(Edge("bound", "final")));
            await finished.Task;
            Assert.False(context.IsSessionResponding("bound"));
            Assert.True(context.IsSessionResponding("other"));
        }
        finally { await context.StopAsync(); }
    }

    private sealed class FakeConnection : IOperatorConnection
    {
        private readonly Channel<GatewayEvent> events = Channel.CreateUnbounded<GatewayEvent>();
        private readonly TaskCompletionSource<string> completion = new(TaskCreationOptions.RunContinuationsAsynchronously);
        public readonly TaskCompletionSource Closing = Barrier(), Closed = Barrier(), SecondApprovalRead = Barrier();
        public TaskCompletionSource? Release, Subscribed, SubscriptionAck;
        public readonly TaskCompletionSource SessionsRead = Barrier(), HistoryRead = Barrier(), Submitted = Barrier();
        public string? PairedDeviceId { get; init; }
        public Task<JsonElement>? SessionsReply;
        public int Subscriptions, EntryWrites, SnapshotReads;
        public ManagementGrant? ManagementGrant { get; init; }
        public string[] SubscribedEvents = [];
        public List<string[]> SubscriptionRequests = [];
        public Func<string[], Task>? Subscribe;
        public bool NoEvents;
        private int approvals;
        public Func<CancellationToken, Task<JsonElement>>? History;
        public ChannelReader<GatewayEvent> Events => events.Reader;
        public Task<string> Completion => completion.Task;
        public bool Legacy;
        public string? LastSend, SessionAgent;
        public JsonElement LastSendParams;
        public bool Allows(string method) => !Legacy || method != "chat.submit";
        public bool SupportsEvent(string name) => !NoEvents;
        public Task SubscribeAsync(string[] names, CancellationToken cancel)
        {
            Subscriptions++;
            SubscribedEvents = names;
            SubscriptionRequests.Add(names);
            Subscribed?.SetResult();
            return Subscribe?.Invoke(names) ?? SubscriptionAck?.Task.WaitAsync(cancel) ?? Task.CompletedTask;
        }
        public Task<JsonElement> CallAsync(string method, object? parameters, CancellationToken cancel)
        {
            if (method is "chat.history" or "sessions.list")
            {
                Assert.True(Subscriptions > 0 && SubscriptionAck?.Task.IsCompletedSuccessfully != false);
                SnapshotReads++;
                (method == "sessions.list" ? SessionsRead : HistoryRead).TrySetResult();
            }
            if (method is "sessions.create" or "agent" or "chat.submit" or "tasks.update" or "config.patch" or "exec.approval.resolve") EntryWrites++;
            if (method == "agent" || method == "chat.submit")
            {
                LastSend = method;
                LastSendParams = JsonSerializer.SerializeToElement(parameters);
            }
            if (method == "chat.submit") Submitted.TrySetResult();
            if (method == "sessions.list" && SessionsReply is not null) return SessionsReply.WaitAsync(cancel);
            if (method == "chat.history") return History!(cancel);
            if (method == "exec.approval.list")
            {
                if (++approvals == 2) SecondApprovalRead.SetResult();
                return Task.FromResult(JsonSerializer.SerializeToElement(Array.Empty<object>()));
            }
            object[] sessions = SessionAgent is null ? [] : [new { key = "bound", agentId = SessionAgent }];
            return Task.FromResult(JsonSerializer.SerializeToElement(new { sessions }));
        }
        public void Push(string name, JsonElement payload = default) => events.Writer.TryWrite(new(name, payload));
        public void Lose() { completion.TrySetResult("transport"); events.Writer.TryComplete(); }
        public async ValueTask DisposeAsync()
        {
            Closing.TrySetResult();
            if (Release is not null) await Release.Task;
            Closed.TrySetResult();
        }
    }
}
