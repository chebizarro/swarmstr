using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;
using static Metiq.App.Gateway.DesktopContract.Method;

namespace Metiq.App;

internal sealed partial class MemoryPage(IOperatorConnection? connection, CancellationToken lifetime, Func<bool> current)
{
    private readonly TextBlock notice = Text("");
    private readonly TextBlock status = Text("");
    private readonly StackPanel results = new() { Spacing = 8 };
    private readonly StackPanel detail = new() { Spacing = 8 };
    private readonly StackPanel editor = new() { Spacing = 8, Visibility = Visibility.Collapsed };
    private readonly TextBox draft = new() { Header = "Memory text", AcceptsReturn = true, TextWrapping = TextWrapping.Wrap, MinHeight = 100 };
    private readonly TextBox subject = new() { Header = "Subject" };
    private readonly ComboBox sessions = new() { Header = "Session", DisplayMemberPath = "Label" };
    private readonly Button next = new() { Content = "Next page", Visibility = Visibility.Collapsed };
    private Dictionary<string, object> selectors = [];
    private string? cursor, expected;
    private MemoryBrowser.ForgetTarget? opened;
    private ContentDialog? confirmation;
    private CancellationTokenSource? viewing;
    private bool busy, recent = true, refreshPending, truncated;
    private readonly HashSet<string> seen = [];
    private readonly StackPanel history = new() { Spacing = 8 };
    private readonly TextBlock truncation = Text("");
    private readonly HashSet<string> seenVersions = [];
    private readonly Button moreVersions = new() { Content = "More versions", Visibility = Visibility.Collapsed };
    private string? lineage, historyCursor;
    private long revision;
    internal StackPanel Content { get; } = new() { Spacing = 10 };
    private bool Allows(string method) => MemoryBrowser.Allows(connection, method);
    private static TextBlock Text(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };
    private static Button Action(string title, Func<Task> action)
    {
        var button = new Button { Content = title };
        button.Click += async (_, _) => await action();
        return button;
    }
    private static ComboBox Filter(string header, string[] values) => new()
    {
        Header = header, ItemsSource = new[] { "Any" }.Concat(values).ToArray(), SelectedIndex = 0
    };
    private static string FilterValue(ComboBox combo) => combo.SelectedIndex > 0 ? (string)combo.SelectedItem : "";

    internal void Start()
    {
        AutomationProperties.SetLiveSetting(notice, AutomationLiveSetting.Polite);
        Content.Children.Add(notice);
        if (Allows(Method_memory_status))
        {
            Content.Children.Add(status);
            Content.Children.Add(Action("Refresh memory status", RefreshStatus));
        }
        if (Allows(Method_memory_search))
        {
            var query = new TextBox { Header = "Search query" };
            Content.Children.Add(query);
            Content.Children.Add(Action("Search", () => string.IsNullOrWhiteSpace(query.Text) ? Task.CompletedTask :
                Load(true, new() { ["query"] = query.Text.Trim() })));
        }
        if (Allows(Method_memory_list))
        {
            var scope = Filter("Scope", MemoryBrowser.Scopes);
            var type = Filter("Type", MemoryBrowser.Types);
            var tag = new TextBox { Header = "Tag" };
            Content.Children.Add(scope); Content.Children.Add(type); Content.Children.Add(tag);
            Content.Children.Add(Action("Browse", () =>
            {
                Dictionary<string, object> request = [];
                foreach (var (key, value) in new[] { ("scopes", FilterValue(scope)), ("types", FilterValue(type)), ("tags", tag.Text.Trim()) })
                    if (value.Length != 0) request[key] = new[] { value };
                return Load(false, request);
            }));
            next.Click += async (_, _) => { if (cursor is { } token) await Load(false, selectors, token); };
            Content.Children.Add(next);
        }
        Content.Children.Add(truncation);
        Content.Children.Add(results);
        Content.Children.Add(detail);
        Content.Children.Add(history);
        moreVersions.Click += async (_, _) =>
        {
            if (lineage is { } id && historyCursor is { } page)
                await Run(token => ReadHistory("lineage", id, page, token));
        };
        Content.Children.Add(moreVersions);
        AddGraph();
        if (Allows(Method_memory_put))
        {
            Content.Children.Add(Action("Add memory", () => { ClearDetail(); Edit(null, ""); return Task.CompletedTask; }));
            editor.Children.Add(subject); editor.Children.Add(draft);
            editor.Children.Add(Action("Save memory", Save));
            editor.Children.Add(Action("Cancel editing", () => { CloseEditor(); return Task.CompletedTask; }));
            Content.Children.Add(editor);
        }
        if (Allows(Method_sessions_list) && (Allows(Method_memory_intents_arm) || Allows(Method_memory_intents_cancel)))
            AddSessionActions();
    }

    internal void Activate()
    {
        if (viewing is not null) return;
        viewing = CancellationTokenSource.CreateLinkedTokenSource(lifetime);
        _ = Run(async token =>
        {
            if (Allows(Method_memory_list)) await ReadRecent([], null, token);
            if (Allows(Method_memory_status)) await ReadStatus(token);
        });
    }

    internal void Reset()
    {
        viewing?.Cancel(); viewing?.Dispose(); viewing = null;
        confirmation?.Hide();
        graphQuery = null; graphPending = false; graphRevision++; ClearGraph();
        recent = true; refreshPending = false; revision++;
        ClearResults(); sessions.ItemsSource = null; notice.Text = ""; status.Text = "";
        foreach (var input in Content.Children.OfType<TextBox>()) input.Text = "";
        foreach (var input in Content.Children.OfType<ComboBox>()) input.SelectedIndex = input == sessions ? -1 : 0;
    }

    private void AddSessionActions()
    {
        Content.Children.Add(Action("Load sessions", () => Run(async token =>
        {
            sessions.ItemsSource = null;
            var reply = await Call(Method_sessions_list, new { limit = 100 }, token);
            var rows = MemoryBrowser.Rows(reply, "sessions").Select(MemoryBrowser.Session.Parse)
                .OfType<MemoryBrowser.Session>().DistinctBy(s => s.Key).ToArray();
            sessions.ItemsSource = rows;
            if (rows.Length == 0) notice.Text = "No addressable sessions found.";
        })));
        Content.Children.Add(sessions);
        if (!Allows(Method_memory_intents_arm) && !Allows(Method_memory_intents_cancel)) return;
        Content.Children.Add(Text("Standing intents for your Nostr DM session"));
        var id = new TextBox { Header = "Intent ID" };
        Content.Children.Add(id);
        if (Allows(Method_memory_intents_arm))
        {
            var trigger = new TextBox { Header = "Trigger" };
            var reminder = new TextBox { Header = "Reminder" };
            Content.Children.Add(trigger); Content.Children.Add(reminder);
            Content.Children.Add(Action("Arm intent", async () =>
            {
                if (await Intent(Method_memory_intents_arm, id.Text, trigger.Text, reminder.Text))
                { trigger.Text = ""; reminder.Text = ""; }
            }));
        }
        if (Allows(Method_memory_intents_cancel)) Content.Children.Add(Action("Cancel intent", async () =>
            { await Intent(Method_memory_intents_cancel, id.Text); }));
    }

    private async Task Run(Func<CancellationToken, Task> action)
    {
        if (busy || !current() || viewing is null || viewing.IsCancellationRequested) return;
        var token = viewing.Token;
        busy = true; notice.Text = ""; Content.IsHitTestVisible = false;
        foreach (var child in Content.Children.OfType<Control>()) child.IsEnabled = false;
        foreach (var panel in new[] { results, detail, editor, history, graphRows, graphEvidence })
            foreach (var child in panel.Children.OfType<Control>()) child.IsEnabled = false;
        try { await action(token); }
        catch (OperationCanceledException) when (token.IsCancellationRequested) { }
        catch (GatewayException e) { if (current() && !token.IsCancellationRequested) notice.Text = Management.ErrorText(e); }
        finally
        {
            busy = false; Content.IsHitTestVisible = true;
            foreach (var child in Content.Children.OfType<Control>()) child.IsEnabled = true;
            foreach (var panel in new[] { results, detail, editor, history, graphRows, graphEvidence })
                foreach (var child in panel.Children.OfType<Control>()) child.IsEnabled = true;
            RefreshRecent();
            RefreshGraph();
        }
    }

    internal void Invalidate()
    {
        InvalidateGraph();
        if (viewing is null || !recent || !Allows(Method_memory_list)) return;
        revision++;
        cursor = null;
        next.Visibility = Visibility.Collapsed;
        refreshPending = true;
        RefreshRecent();
    }

    private void RefreshRecent()
    {
        if (busy || !refreshPending || viewing is null || !current()) return;
        refreshPending = false;
        _ = Run(token => ReadRecent(selectors, null, token));
    }

    private Task<JsonElement> Call(string method, object parameters, CancellationToken token) =>
        MemoryBrowser.Call(connection, method, parameters, token);

    private Task RefreshStatus() => Run(ReadStatus);

    private async Task ReadStatus(CancellationToken token)
    {
        var reply = await Call(Method_memory_status, new { }, token);
        status.Text = "Memory status: " + string.Join(" · ", new[] { reply.String("status"), reply.String("authority") }.OfType<string>());
    }

    private void CloseEditor() { draft.Text = ""; subject.Text = ""; expected = null; editor.Visibility = Visibility.Collapsed; }
    private void ClearText() { opened = null; detail.Children.Clear(); CloseEditor(); }
    private void ClearDetail()
    {
        ClearText(); history.Children.Clear(); seenVersions.Clear(); lineage = historyCursor = null;
        moreVersions.Visibility = Visibility.Collapsed;
    }
    private void ClearList()
    {
        results.Children.Clear(); seen.Clear(); cursor = null; truncated = false; truncation.Text = "";
        next.Visibility = Visibility.Collapsed;
    }
    private void ClearResults() { ClearDetail(); ClearList(); selectors = []; }

    private Task Load(bool search, Dictionary<string, object> parameters, string? page = null) => Run(async token =>
    {
        recent = !search; refreshPending = false;
        if (!search) { await ReadRecent(parameters, page, token); return; }
        ClearResults();
        Dictionary<string, object> request = new(parameters) { ["limit"] = 30 };
        var reply = await Call(Method_memory_search, request, token);
        DisplayList(reply, true);
    });

    private async Task ReadRecent(Dictionary<string, object> filters, string? page, CancellationToken token)
    {
        selectors = filters;
        if (page is null) ClearList();
        var generation = revision;
        JsonElement reply;
        try { reply = await Call(Method_memory_list, MemoryBrowser.Recent(filters, page), token); }
        catch (GatewayException error) when (page is not null && MemoryBrowser.Stale(error))
        {
            await ReadRecent(filters, null, token);
            return;
        }
        if (generation != revision) return;
        DisplayList(reply, false);
    }

    private void DisplayList(JsonElement reply, bool search)
    {
        foreach (var row in MemoryBrowser.Rows(reply, search ? "results" : "records").Select(r => MemoryBrowser.Record.Parse(r, search))
                     .OfType<MemoryBrowser.Record>().Where(r => seen.Add(r.Id)))
        {
            results.Children.Add(Allows(Method_memory_get) && Allows(Method_memory_graph_get) ? Action(row.Name, () => Open(row)) : Text(row.Name));
            if (row.Metadata.Length != 0) results.Children.Add(Text(row.Metadata));
            results.Children.Add(Text(row.Summary));
        }
        cursor = search ? null : reply.String("nextCursor");
        next.Visibility = cursor is { Length: > 0 } ? Visibility.Visible : Visibility.Collapsed;
        if (results.Children.Count == 0) notice.Text = "No memories found.";
        truncated |= reply.At("truncated").ValueKind == JsonValueKind.True;
        if (truncated) truncation.Text = "Results are truncated. Narrow the filters.";
    }

    private Task Open(MemoryBrowser.Record row) => Run(async token =>
    {
        ClearDetail();
        await ReadHistory("record", row.Id, null, token);
        if (lineage is { } id) await OpenHead(id, token);
        else notice.Text = "Record unavailable.";
    });

    private async Task ReadHistory(string kind, string id, string? page, CancellationToken token)
    {
        if (page is null)
        {
            history.Children.Clear(); seenVersions.Clear(); historyCursor = null;
            moreVersions.Visibility = Visibility.Collapsed;
        }
        Dictionary<string, object> request = new() { ["root"] = new { kind, id }, ["history"] = true, ["limit"] = 30 };
        if (page is not null) request["cursor"] = page;
        JsonElement reply;
        try { reply = await Call(Method_memory_graph_get, request, token); }
        catch (GatewayException error) when (page is not null && MemoryBrowser.Stale(error))
        {
            await ReadHistory(kind, id, null, token);
            return;
        }
        var nodes = MemoryBrowser.Rows(reply, "nodes").Select(node => node.At("record")).ToArray();
        lineage = kind == "lineage" ? id : nodes.Select(node => node.String("lineageId")).OfType<string>().FirstOrDefault();
        if (lineage is { } root)
        {
            if (page is null)
            {
                history.Children.Add(Text("Version history"));
                history.Children.Add(Action("Open current version", () => Run(ct => OpenHead(root, ct))));
            }
            foreach (var version in nodes.Select(node => MemoryBrowser.Record.Parse(node, false))
                         .OfType<MemoryBrowser.Record>().Where(row => seenVersions.Add(row.Id)))
            {
                history.Children.Add(Action($"{version.Name} ({version.Id})", () => Run(async ct =>
                {
                    ClearText();
                    var head = await Head(root, ct);
                    var currentVersion = MemoryBrowser.Record.Parse(head, false);
                    await ReadText(currentVersion is { } currentRow && currentRow.Id == version.Id ? currentRow : version,
                        currentVersion?.Id != version.Id, head, ct);
                })));
            }
        }
        historyCursor = reply.String("nextCursor");
        moreVersions.Visibility = historyCursor is null ? Visibility.Collapsed : Visibility.Visible;
        if (reply.At("truncated").ValueKind == JsonValueKind.True && page is null) history.Children.Add(Text("Version history is truncated."));
    }

    private async Task<JsonElement> Head(string lineageId, CancellationToken token)
    {
        var reply = await Call(Method_memory_graph_get, new { root = new { kind = "lineage", id = lineageId }, limit = 1 }, token);
        return MemoryBrowser.Rows(reply, "nodes").FirstOrDefault(node => node.String("kind") == "lineage" && node.String("id") == lineageId).At("record");
    }

    private async Task OpenHead(string id, CancellationToken token)
    {
        ClearText();
        var head = await Head(id, token);
        if (MemoryBrowser.Record.Parse(head, false) is not { } row) { notice.Text = "Current record unavailable."; return; }
        await ReadText(row, false, head, token);
    }

    private async Task ReadText(MemoryBrowser.Record row, bool historical, JsonElement head, CancellationToken token)
    {
        Dictionary<string, object> request = new() { ["reference"] = row.Reference };
        if (historical) request["history"] = true;
        var reply = await Call(Method_memory_get, request, token);
        if (reply.String("status") != "ok" || reply.At("reference").String("id") != row.Id || reply.String("text") is not { } text)
        { notice.Text = "Record unavailable. Browse or search again."; return; }
        detail.Children.Add(Text(historical ? $"Historical version: {row.Name}" : $"Current record: {row.Name}"));
        detail.Children.Add(Text(text));
        var target = new MemoryBrowser.ForgetTarget(row.Id, row.Name, reply.At("reference").String("revision"), reply.String("agentId"));
        opened = target;
        if (Allows(Method_memory_record_forget)) detail.Children.Add(Action("Forget record…", () => ConfirmForget(target)));
        if (reply.At("truncated").ValueKind == JsonValueKind.True || reply.At("nextFrom").ValueKind != JsonValueKind.Undefined)
            detail.Children.Add(Text("Text is truncated; editing is unavailable."));
        else if (!historical && Allows(Method_memory_put))
        {
            detail.Children.Add(Action("Edit text", () => { Edit(row.Id, text); return Task.CompletedTask; }));
            var pin = head.At("pinned").ValueKind;
            if (pin is JsonValueKind.True or JsonValueKind.False)
            {
                bool pinned = pin == JsonValueKind.True;
                var toggle = new Button { Content = pinned ? "Unpin" : "Pin" };
                toggle.Click += async (_, _) => await Run(async ct =>
                {
                    await MemoryBrowser.Pin(connection, row.Id, text, !pinned, ct);
                    pinned = !pinned; toggle.Content = pinned ? "Unpin" : "Pin";
                });
                detail.Children.Add(toggle);
            }
        }
    }

    private void Edit(string? id, string text)
    {
        CloseEditor(); expected = id; draft.Text = text;
        subject.Visibility = id is null ? Visibility.Visible : Visibility.Collapsed;
        editor.Visibility = Visibility.Visible; draft.Focus(FocusState.Programmatic);
    }
    private Task Save() => Run(async token =>
    {
        if (string.IsNullOrWhiteSpace(draft.Text)) { notice.Text = "Enter memory text."; return; }
        Dictionary<string, object> request = new() { ["text"] = draft.Text.Trim() };
        if (expected is not null) request["id"] = expected;
        else if (!string.IsNullOrWhiteSpace(subject.Text)) request["subject"] = subject.Text.Trim();
        var reply = await Call(Method_memory_put, request, token);
        if (reply.At("record").String("id") is not { Length: > 0 }) throw new GatewayException("indeterminate");
        ClearResults(); notice.Text = "Memory saved. Browse or search to see the current record.";
    });

    private async Task ConfirmForget(MemoryBrowser.ForgetTarget target)
    {
        if (busy || confirmation is not null || viewing is null || !current() || Content.XamlRoot is null ||
            !Equals(target, opened) || !Allows(Method_memory_record_forget)) return;
        var screen = viewing;
        confirmation = new ContentDialog
        {
            XamlRoot = Content.XamlRoot, Title = "Forget memory record?",
            Content = Text($"Forget the record {target.Label}? Forgetting the current version removes the entire lineage. This cannot be undone."),
            PrimaryButtonText = "Forget record", CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Close
        };
        ContentDialogResult choice;
        try { choice = await confirmation.ShowAsync(); }
        finally { confirmation = null; }
        if (choice != ContentDialogResult.Primary || !ReferenceEquals(screen, viewing)) return;
        await Run(async token =>
        {
            var reply = await MemoryBrowser.Forget(connection, target, true, Equals(target, opened), token);
            if (reply is not { } value) return;
            var retired = value.At("lineageForgotten").ValueKind;
            if (value.String("id") != target.Id || retired is not (JsonValueKind.True or JsonValueKind.False))
                throw new GatewayException("indeterminate");
            ClearResults();
            notice.Text = retired == JsonValueKind.True ? "Memory lineage forgotten." : "Memory version forgotten.";
        });
    }

    private async Task<bool> Intent(string method, string id, string? trigger = null, string? reminder = null)
    {
        if (sessions.SelectedItem is not MemoryBrowser.Session target || string.IsNullOrWhiteSpace(id) ||
            method == Method_memory_intents_arm && (string.IsNullOrWhiteSpace(trigger) || string.IsNullOrWhiteSpace(reminder)))
        { notice.Text = "Select a session and fill in the intent fields."; return false; }
        var parameters = target.Parameters(); parameters["id"] = id.Trim();
        if (trigger is not null && reminder is not null) { parameters["trigger"] = trigger.Trim(); parameters["reminder"] = reminder.Trim(); }
        bool success = false;
        await Run(async token =>
        {
            var reply = await Call(method, parameters, token);
            if (reply.String("id") != id.Trim() || reply.String("status") is not { } state) throw new GatewayException("indeterminate");
            notice.Text = $"Standing intent {id.Trim()}: {state}"; success = true;
        });
        return success;
    }
}
