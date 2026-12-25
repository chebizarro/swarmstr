using System.Text.Json;
using Xunit;

namespace Metiq.Tests;

public sealed class SnapshotTests
{
    private static JsonElement Page(string kind, string cursor, string text, string? older = null) =>
        JsonSerializer.SerializeToElement(new { kind, sessionKey = "s", deltaCursor = cursor, olderCursor = older,
            stateRevision = new { inFlightRun = cursor }, messages = new[] { new { entry_id = text, text } } });

    [Fact]
    public void HistoryOlderPagePreservesCheckpoint()
    {
        var history = new HistoryProjection();
        Assert.True(history.Apply("s", Page("full", "latest", "two", "back"), null, default));
        var revision = history.Revision;
        Assert.True(history.Prepend("s", Page("full", "older", "one"), "back"));
        Assert.Equal("latest", history.Cursor);
        Assert.Equal(revision, history.Revision);
        Assert.False(history.Apply("s", Page("delta", "next", "three"), "older", revision));
        Assert.True(history.Apply("s", Page("delta", "next", "three"), "latest", revision));
        Assert.Equal(new[] { "one", "two", "three" }, HistoryProjection.Messages(history.Display()).Select(row => row.String("text")));
    }

    [Fact]
    public async Task SnapshotReadCoalescesMultipleInvalidations()
    {
        var read = new SnapshotRead();
        var release = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        int calls = 0;
        Task Read() => ++calls == 1 ? release.Task : Task.CompletedTask;
        var initial = read.RefreshAsync(Read);
        Assert.Equal(1, calls);
        await read.RefreshAsync(Read);
        await read.RefreshAsync(Read);
        Assert.Equal(1, calls);
        release.SetResult();
        await initial;
        Assert.Equal(2, calls);
    }
}
