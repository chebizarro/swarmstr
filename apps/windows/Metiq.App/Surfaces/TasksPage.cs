using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed class TasksPage : IDisposable
{
    private readonly DaemonContext context;
    private readonly IOperatorConnection? owner;
    private readonly long generation;
    private readonly CancellationTokenSource lifetime = new();
    private readonly CancellationToken cancel;
    private readonly TextBlock status = new() { TextWrapping = TextWrapping.Wrap };
    private readonly StackPanel rows = new() { Spacing = 8 };
    private readonly ComboBox tab = new() { Header = "View", ItemsSource = new[] { "Tasks", "Plans", "Subagents", "Boards", "Suggestions" } };
    private readonly TextBox lookup = new() { Header = "Plan ID" };
    private readonly TaskVisualOrder order;
    private Dictionary<string, JsonElement> inventory = [];
    private string? selected;
    private string plan = "", board = "";
    private bool busy, dirty, disposed;
    private long lastRevision = -1;
    private int selectionEpoch;
    private ContentDialog? dialog;
    internal StackPanel Content { get; } = new() { Spacing = 8 };

    internal TasksPage(DaemonContext context, TaskVisualOrder order)
    {
        this.context = context;
        this.order = order;
        owner = context.Connection;
        generation = context.Generation;
        cancel = lifetime.Token;
        tab.SelectedIndex = 0;
        Content.Children.Add(tab);
        Content.Children.Add(status);
        var search = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8 };
        search.Children.Add(lookup);
        var open = Button("Open", () => {
            if (tab.SelectedIndex == 1) plan = lookup.Text.Trim();
            if (tab.SelectedIndex == 3) board = lookup.Text.Trim();
            selectionEpoch++;
            Invalidate();
        });
        search.Children.Add(open);
        Content.Children.Add(search);
        Content.Children.Add(Button("Refresh", Invalidate));
        Content.Children.Add(rows);
        lookup.Visibility = open.Visibility = Visibility.Collapsed;
        tab.SelectionChanged += (_, _) => SelectTab();
        void SelectTab()
        {
            selectionEpoch++;
            bool isPlan = tab.SelectedIndex == 1;
            bool show = isPlan ? Allows(TasksContract.Plans, "plans.get") :
                tab.SelectedIndex == 3 && Allows(TasksContract.Boards, "board.get");
            lookup.Header = isPlan ? "Plan ID" : "Session key";
            lookup.Text = isPlan ? plan : board;
            lookup.Visibility = open.Visibility = show ? Visibility.Visible : Visibility.Collapsed;
            Invalidate();
        }
    }

    internal bool Matches(DaemonContext value) => !disposed && value == context && owner == value.Connection && generation == value.Generation;
    private bool Current => !disposed && owner is not null && Matches(context) && context.Status == "ready";
    internal void Update()
    {
        if (lastRevision == context.TasksRevision && !(owner is not null && context.Status == "ready" && lastRevision == -1)) return;
        if (!Current) { status.Text = "Connect to a daemon to view tasks."; return; }
        lastRevision = context.TasksRevision;
        Invalidate();
    }
    public void Dispose() { disposed = true; lifetime.Cancel(); dialog?.Hide(); lifetime.Dispose(); }

    private bool Allows(string feature, string method) => Current && TasksContract.Allows(owner, feature, method);
    private Task<JsonElement> Call(string feature, string method, object args) =>
        TasksContract.Call(owner!, feature, method, args, cancel);
    private static TextBlock Label(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap, IsTextSelectionEnabled = true };
    private static Button Button(string text, Action action)
    {
        var button = new Button { Content = text };
        button.Click += (_, _) => action();
        return button;
    }
    private static IEnumerable<JsonElement> Items(JsonElement document, string field) =>
        document.At(field) is { ValueKind: JsonValueKind.Array } values ? values.EnumerateArray().ToArray() : [];
    private void Invalidate()
    {
        if (!Current) return;
        dirty = true;
        if (!busy) _ = Run(async () => { dirty = false; await Load(); });
    }

    private async Task Run(Func<Task> action)
    {
        if (!Current || busy) return;
        busy = true;
        rows.IsHitTestVisible = false;
        status.Text = "";
        try { await action(); }
        catch (GatewayException ex) { if (Current) status.Text = ex.IsPermissionDenial || ex.Code == "denied" ? "The daemon denied access." : "Could not confirm the operation. Refresh before trying again."; }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        catch (Exception ex) when (ex is InvalidOperationException or ArgumentException or JsonException or IOException or Microsoft.Data.Sqlite.SqliteException)
        { if (Current) status.Text = "The task data or local edit could not be read."; }
        finally
        {
            busy = false;
            rows.IsHitTestVisible = true;
            if (dirty) Invalidate();
        }
    }

    private async Task Load()
    {
        var epoch = selectionEpoch;
        bool StillSelected() => Current && epoch == selectionEpoch;
        var result = new StackPanel { Spacing = 8 };
        switch (tab.SelectedIndex)
        {
            case 0:
                if (Allows(TasksContract.Actions, "tasks.create")) result.Children.Add(Button("New task…", () => _ = Edit(default)));
                if (Allows(TasksContract.Read, "tasks.list"))
                {
                    var document = await Call(TasksContract.Read, "tasks.list", new { limit = 500 });
                    if (!StillSelected()) return;
                    inventory = Items(document,"tasks").Where(row => row.Text("task_id") is { Length: > 0 })
                        .DistinctBy(row => row.Text("task_id")).ToDictionary(row => row.Text("task_id")!);
                    order.Reconcile(inventory.Keys);
                    var list = new StackPanel { Spacing = 4 };
                    RenderOrder(list);
                    result.Children.Add(list);
                    if (selected is { } id && inventory.ContainsKey(id))
                    {
                        var detail = await Call(TasksContract.Read, "tasks.get", new { task_id = id });
                        if (!StillSelected()) return;
                        var task = detail.At("task");
                        if (task.Text("task_id") != id) throw new GatewayException("protocol");
                        Detail(result, task, detail, id);
                    }
                }
                else result.Children.Add(Label("Task inventory is unavailable."));
                break;
            case 1:
                if (plan.Length == 0) { result.Children.Add(Label("Open a plan by its ID.")); break; }
                if (!Allows(TasksContract.Plans, "plans.get")) break;
                var projection = await Call(TasksContract.Plans, "plans.get", new { plan_id = plan });
                if (!StillSelected()) return;
                var record = projection.At("plan");
                if (record.Text("plan_id") != plan) throw new GatewayException("protocol");
                result.Children.Add(Label($"{record.Text("title")} · {record.Text("status")}"));
                foreach (var step in Items(record, "steps")) result.Children.Add(Label(step.Text("title") ?? "Step"));
                var decisions = Items(projection, "approvals").Select(row => row.Text("decision")).ToArray();
                result.Children.Add(Label(decisions.Length == 0 ? "No decisions recorded" : string.Join(", ", decisions)));
                break;
            case 2:
                result.Children.Add(Label("Live run controls are not available through the desktop gateway."));
                break;
            case 3:
                if (board.Length == 0) { result.Children.Add(Label("Open a board by its session key.")); break; }
                if (!Allows(TasksContract.Boards, "board.get")) break;
                var snapshot = await Call(TasksContract.Boards, "board.get", new { sessionKey = board });
                if (!StillSelected()) return;
                if (snapshot.Text("sessionKey") != board) throw new GatewayException("protocol");
                foreach (var widget in Items(snapshot, "widgets"))
                {
                    var kind = widget.Text("contentKind") ?? "unknown";
                    var subtitle = kind switch {
                        "plugin" => widget.Text("pluginKind") ?? "Plugin widget",
                        "html" or "mcp-app" or "canvas-doc" => $"This {kind} widget requires a later desktop version.",
                        _ => "Unsupported widget."
                    };
                    result.Children.Add(new ContentControl { Content = Label($"{widget.Text("title") ?? widget.Text("name")}\n{subtitle}"), Padding = new Thickness(12) });
                }
                break;
            case 4:
                if (!Allows(TasksContract.Suggestions, "taskSuggestions.list")) break;
                var suggestions = await Call(TasksContract.Suggestions, "taskSuggestions.list", new { });
                if (!StillSelected()) return;
                foreach (var suggestion in Items(suggestions, "suggestions"))
                {
                    if (suggestion.Text("id") is not { Length: > 0 } suggestionId) continue;
                    result.Children.Add(Label($"{suggestion.Text("title")}\n{suggestion.Text("tldr")}"));
                    foreach (var (caption, method) in new[] { ("Accept", "taskSuggestions.accept"), ("Dismiss", "taskSuggestions.dismiss") })
                        if (Allows(TasksContract.Suggestions, method))
                            result.Children.Add(Button(caption, () => Mutate(TasksContract.Suggestions, method, new { taskId = suggestionId })));
                }
                break;
        }
        if (!StillSelected()) return;
        rows.Children.Clear();
        rows.Children.Add(result);
    }

    private void RenderOrder(StackPanel list)
    {
        list.Children.Clear();
        if (order.Ids.Count == 0) list.Children.Add(Label("No tasks"));
        foreach (var id in order.Ids)
        {
            var title = inventory[id].Text("title") ?? id;
            var line = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 4 };
            line.Children.Add(Button(title, () => { selected = id; selectionEpoch++; Invalidate(); }));
            if (TasksContract.LocalOrder)
                foreach (var (caption, delta) in new[] { ("↑", -1), ("↓", 1) })
                {
                    var move = Button(caption, () => { order.Move(id, delta); RenderOrder(list); });
                    AutomationProperties.SetName(move, $"Move {title} {(delta < 0 ? "up" : "down")}");
                    move.IsEnabled = delta < 0 ? order.Ids[0] != id : order.Ids[^1] != id;
                    line.Children.Add(move);
                }
            list.Children.Add(line);
        }
    }

    private void Detail(StackPanel result, JsonElement task, JsonElement detail, string id)
    {
        var state = task.Text("status") ?? "";
        result.Children.Add(Label($"{task.Text("title")} · {state}\n{task.Text("instructions")}"));
        result.Children.Add(Label("Agent: " + (task.Text("assigned_agent") ?? "Unassigned")));
        result.Children.Add(Label("Dependencies: " + string.Join(", ", Items(task, "dependencies").Select(d => d.GetString()))));
        result.Children.Add(Label("Authority: " + (task.At("authority").Text("autonomy_mode") ?? "Not specified")));
        foreach (var run in Items(detail, "runs")) result.Children.Add(Label($"{run.Text("run_id")} · {run.Text("status")}"));
        if (task.Text("plan_id") is { Length: > 0 } planId && Allows(TasksContract.Plans, "plans.get"))
            result.Children.Add(Button("View plan", () => { plan = planId; tab.SelectedIndex = 1; }));
        if (task.Text("session_id") is { Length: > 0 } session && Allows(TasksContract.Boards, "board.get"))
            result.Children.Add(Button("View board", () => { board = session; tab.SelectedIndex = 3; }));
        if ((state is "pending" or "planned" or "ready" or "blocked") && string.IsNullOrEmpty(task.Text("current_run_id")) && Allows(TasksContract.Edit, "tasks.update"))
            result.Children.Add(Button("Edit task…", () => _ = Edit(task)));
        if ((state is "pending" or "planned" or "ready" or "blocked" or "failed") && Allows(TasksContract.Actions, "tasks.resume"))
            result.Children.Add(Button("Resume task", () => Mutate(TasksContract.Actions, "tasks.resume", new { task_id = id })));
        if ((state is not ("completed" or "cancelled")) && Allows(TasksContract.Actions, "tasks.cancel"))
            result.Children.Add(Button("Cancel task…", async () => {
                if (await Confirm(new ContentDialog { Title = "Cancel this task?", PrimaryButtonText = "Cancel Task", CloseButtonText = "Keep Task" }))
                    Mutate(TasksContract.Actions, "tasks.cancel", new { task_id = id });
            }));
    }

    private async Task<bool> Confirm(ContentDialog prompt)
    {
        if (!Current || dialog is not null || Content.XamlRoot is null) return false;
        var epoch = selectionEpoch;
        dialog = prompt;
        prompt.XamlRoot = Content.XamlRoot;
        try { return await prompt.ShowAsync() == ContentDialogResult.Primary && Current && epoch == selectionEpoch; }
        finally { dialog = null; }
    }

    private async Task Edit(JsonElement snapshot)
    {
        bool create = snapshot.ValueKind == JsonValueKind.Undefined;
        var title = new TextBox { Header = "Title", Text = create ? "" : snapshot.Text("title") ?? "" };
        var instructions = new TextBox { Header = "Instructions", Text = create ? "" : snapshot.Text("instructions") ?? "",
            AcceptsReturn = true, TextWrapping = TextWrapping.Wrap, MinHeight = 90 };
        var fields = new StackPanel { Spacing = 8 };
        fields.Children.Add(title); fields.Children.Add(instructions);
        var prompt = new ContentDialog { Title = create ? "New task" : "Edit task", Content = fields, PrimaryButtonText = "Save", CloseButtonText = "Cancel" };
        void Validate() => prompt.IsPrimaryButtonEnabled = title.Text.Trim().Length > 0 && instructions.Text.Trim().Length > 0;
        title.TextChanged += (_, _) => Validate();
        instructions.TextChanged += (_, _) => Validate();
        Validate();
        if (!await Confirm(prompt)) return;
        if (create) Mutate(TasksContract.Actions, "tasks.create", new { task = new { title = title.Text, instructions = instructions.Text } });
        else await Run(async () => {
            var state = await TasksContract.Save(context, owner!, snapshot, title.Text, instructions.Text, cancel);
            if (!Current) return;
            if (state != "applied") status.Text = $"Task edit: {state}.";
            await Load();
        });
    }

    private void Mutate(string feature, string method, object args) => _ = Run(async () =>
    {
        await Call(feature, method, args);
        if (Current) await Load();
    });
}
