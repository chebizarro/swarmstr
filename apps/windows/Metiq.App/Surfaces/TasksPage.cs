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
    private string plan = "", board = "", subagentParent = "";
    private bool busy, dirty, disposed;
    private long lastRevision = -1, pendingRevision = -1, canvasRevision = -1;
    private IReadOnlyList<DesktopPendingEdits.Edit> pending = [];
    private HashSet<string> savedAgents = [];
    private int selectionEpoch;
    private ContentDialog? dialog;
    internal StackPanel Content { get; } = new() { Spacing = 8 };

    internal TasksPage(DaemonContext context, TaskVisualOrder order)
    {
        this.context = context;
        this.order = order;
        owner = context.Status == "ready" ? context.Connection : null;
        generation = context.Generation;
        cancel = lifetime.Token;
        tab.SelectedIndex = 0;
        Content.Children.Add(tab);
        Content.Children.Add(status);
        var search = new StackPanel { Spacing = ShellStyle.SectionSpacing };
        search.Children.Add(lookup);
        var open = Button("Open", () => {
            if (tab.SelectedIndex == 1) plan = lookup.Text.Trim();
            if (tab.SelectedIndex == 2) subagentParent = lookup.Text.Trim();
            if (tab.SelectedIndex == 3) board = lookup.Text.Trim();
            selectionEpoch++;
            rows.Children.Clear();
            Invalidate();
        });
        ShellStyle.Primary(open);
        search.Children.Add(open);
        Content.Children.Add(search);
        Content.Children.Add(rows);
        lookup.Visibility = open.Visibility = Visibility.Collapsed;
        tab.SelectionChanged += (_, _) => SelectTab();
        void SelectTab()
        {
            selectionEpoch++;
            rows.Children.Clear();
            bool isPlan = tab.SelectedIndex == 1;
            bool show = isPlan ? Allows(TasksContract.Plans, "plans.get") :
                tab.SelectedIndex == 2 ? Allows(TasksContract.Subagents, "subagents.list") :
                tab.SelectedIndex == 3 && Allows(TasksContract.Boards, "board.get");
            lookup.Header = isPlan ? "Plan ID" : tab.SelectedIndex == 2 ? "Parent session key" : "Session key";
            lookup.Text = isPlan ? plan : tab.SelectedIndex == 2 ? subagentParent : board;
            lookup.Visibility = open.Visibility = show ? Visibility.Visible : Visibility.Collapsed;
            Invalidate();
        }
    }

    internal bool Matches(DaemonContext value) => !disposed && value == context && owner == (value.Status == "ready" ? value.Connection : null) && generation == value.Generation;
    private bool Current => !disposed && owner is not null && Matches(context) && context.Status == "ready";
    private bool Offline => !disposed && Matches(context) && owner is null && context.Storage?.PendingDevice is not null;
    private bool Active => Current || Offline;
    internal void Update()
    {
        if (!Active) { status.Text = "Connect to a daemon to edit tasks. No offline editor is available."; return; }
        bool canvasChanged = canvasRevision != context.CanvasRevision;
        canvasRevision = context.CanvasRevision;
        if (lastRevision == context.TasksRevision && pendingRevision == context.PendingEditRevision && !(canvasChanged && tab.SelectedIndex == 3)) return;
        lastRevision = context.TasksRevision;
        pendingRevision = context.PendingEditRevision;
        if (tab.SelectedIndex == 3)
        {
            // Retire the previous network grants before requesting a new snapshot.
            selectionEpoch++;
            rows.Children.Clear();
        }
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
    internal bool CanRefresh => Active;
    internal void Refresh() => Invalidate();

    private void Invalidate()
    {
        if (!Active) return;
        dirty = true;
        if (!busy) _ = Run(async () => { dirty = false; await Load(); });
    }

    private async Task Run(Func<Task> action)
    {
        if (!Active || busy) return;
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
        bool StillSelected() => Active && epoch == selectionEpoch;
        var storage = context.Storage;
        pending = storage?.PendingDevice is { } device ? await storage.UsePendingEditsAsync(device,
            edits => edits.List().Where(row => row.State != "applied").ToArray()) : [];
        if (!StillSelected()) return;
        var result = new StackPanel { Spacing = 8 };
        switch (tab.SelectedIndex)
        {
            case 0:
                if (Offline)
                {
                    var cachedTasks = await storage!.ReadEditorSnapshotAsync(DesktopSnapshotKind.Tasks);
                    var agents = await storage.ReadEditorSnapshotAsync(DesktopSnapshotKind.Agents);
                    if (!StillSelected()) return;
                    savedAgents = agents.ValueKind == JsonValueKind.Array ? agents.EnumerateArray().Select(a => a.GetString() ?? "").ToHashSet() : [];
                    inventory = Items(cachedTasks, "tasks").ToDictionary(row => row.Text("task_id")!);
                    order.Reconcile(inventory.Keys);
                    result.Children.Add(Label("Saved Tasks / Offline"));
                    RenderOrder(result);
                    if (selected is { } cached && inventory.TryGetValue(cached, out var task)) Detail(result, task, default, cached);
                    break;
                }
                if (Allows(TasksContract.Actions, "tasks.create")) result.Children.Add(Button("New task…", () => _ = Edit(default)));
                if (Allows(TasksContract.Read, "tasks.list"))
                {
                    var document = await Call(TasksContract.Read, "tasks.list", new { limit = 500 });
                    if (!StillSelected()) return;
                    inventory = Items(document,"tasks").Where(row => row.Text("task_id") is { Length: > 0 })
                        .DistinctBy(row => row.Text("task_id")).ToDictionary(row => row.Text("task_id")!);
                    if (storage?.Enabled == true && owner?.PairedDeviceId is { } paired)
                    {
                        var allowedFields = new HashSet<string>(["task_id", "title", "instructions", "revision", "status", "current_run_id", "assigned_agent", "dependencies"]);
                        await storage.SaveProjectionAsync(paired, DesktopSnapshotKind.Tasks, "", JsonSerializer.SerializeToElement(new {
                            tasks = inventory.Values.Take(500).Select(task => task.EnumerateObject().Where(field => allowedFields.Contains(field.Name)).ToDictionary(field => field.Name, field => field.Value)).ToArray()
                        }), cancel);
                        if (owner.Allows("agents.list"))
                        {
                            var agents = await owner.CallAsync("agents.list", new { }, cancel);
                            await storage.SaveProjectionAsync(paired, DesktopSnapshotKind.Agents, "", JsonSerializer.SerializeToElement(
                                Items(agents, "agents").Select(row => row.Text("agent_id")).OfType<string>().Distinct().ToArray()), cancel);
                        }
                        if (!StillSelected()) return;
                    }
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
                else
                {
                    var unavailable = ShellStyle.Status();
                    ShellStyle.Show(unavailable, "Task inventory is unavailable for this connection.");
                    result.Children.Add(unavailable);
                }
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
                if (!Allows(TasksContract.Subagents, "subagents.list"))
                {
                    result.Children.Add(Label("Subagents are unavailable on this connection."));
                    break;
                }
                var parent = subagentParent;
                if (parent.Length == 0)
                {
                    result.Children.Add(Label("Open a parent session by its key."));
                    break;
                }
                var subagents = await Call(TasksContract.Subagents, "subagents.list", new { parent_session_id = parent });
                if (!StillSelected()) return;
                if (subagents.At("records").ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
                var records = Items(subagents, "records").ToArray();
                if (records.Length == 0) result.Children.Add(Label("No subagents for this session."));
                foreach (var row in records)
                {
                    var generation = row.At("generation");
                    if (row.Text("parent_session_id") != parent || row.Text("run_id") is not { Length: > 0 } run ||
                        generation.ValueKind != JsonValueKind.Number || !generation.TryGetInt32(out var version) || version <= 0)
                        throw new GatewayException("protocol");
                    var running = row.Text("status") == "running";
                    result.Children.Add(Label($"{row.Text("message")}\n{row.Text("status")} · {row.Text("session_id")}"));
                    if (!running) continue;
                    bool TargetCurrent() => Current && epoch == selectionEpoch && tab.SelectedIndex == 2 && subagentParent == parent;
                    var steer = Button("Steer…", () => {
                        if (TargetCurrent()) _ = SteerSubagent(parent, run, version, epoch);
                    });
                    steer.IsEnabled = Allows(TasksContract.SubagentControls, "subagents.steer");
                    result.Children.Add(steer);
                    var stop = Button("Stop…", async () => {
                        if (TargetCurrent() && await Confirm(new ContentDialog { Title = "Stop this subagent?", PrimaryButtonText = "Stop Subagent", CloseButtonText = "Keep Running" }))
                            SubagentAction("subagents.stop", "cancellation_requested", run, parent, epoch,
                                new { parent_session_id = parent, run_id = run, generation = version });
                    });
                    stop.IsEnabled = Allows(TasksContract.SubagentControls, "subagents.stop");
                    result.Children.Add(stop);
                }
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
                    if (kind == "native-descriptor" && widget.At("nativeDescriptor").ValueKind == JsonValueKind.Object)
                    {
                        result.Children.Add(await NativeBoardCard(widget, board, epoch, lastRevision));
                        if (!StillSelected()) return;
                        continue;
                    }
                    if (kind is "canvas-doc" or "html")
                    {
                        long boardRevision = context.TasksRevision;
                        bool CurrentCard() => StillSelected() && context.TasksRevision == boardRevision;
                        var card = kind == "html" ? await NativeBoardCard(widget, board, epoch, boardRevision) : new StackPanel { Spacing = 4 };
                        if (!StillSelected()) return;
                        if (kind == "canvas-doc")
                        {
                            card.Children.Add(Label(widget.Text("title") ?? widget.Text("name") ?? "Widget"));
                            card.Children.Add(widget.Text("canvasDocId") is { Length: > 0 } id ?
                                CanvasContent.Document(owner!, id, cancel, CurrentCard) : Label("Canvas reference is unavailable."));
                        }
                        else card.Children.Add(CanvasContent.BoardHtml(widget, context.Profile.Endpoint, owner!, cancel, CurrentCard));
                        result.Children.Add(card);
                        continue;
                    }
                    var subtitle = kind switch {
                        "plugin" => widget.Text("pluginKind") ?? "Plugin widget",
                        "mcp-app" => "This MCP app widget requires a later desktop version.",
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
        var draft = pending.FirstOrDefault(row => row.Target.TaskId == id);
        result.Children.Add(Label($"{task.Text("title")} · {state}"));
        PendingField("title");
        result.Children.Add(Label(task.Text("instructions") ?? ""));
        PendingField("instructions");
        void PendingField(string field)
        {
            if (draft is null || !DesktopPendingEdits.Assignments(draft).TryGetValue(field, out var value)) return;
            result.Children.Add(Label($"Pending {field}: {value}"));
            if (draft.State != "submitting") result.Children.Add(Button($"Discard Pending {field}", () => _ = Run(async () => {
                await PendingEditsView.Revise(context, draft, DesktopPendingEdits.Assignments(draft).Keys.Where(key => key != field).ToHashSet());
                await Load();
            })));
        }
        var agent = task.Text("assigned_agent");
        result.Children.Add(Label("Agent: " + (agent ?? "Unassigned") + (Offline && agent is not null && !savedAgents.Contains(agent) ? " (not in saved catalog)" : "")));
        result.Children.Add(Label("Dependencies: " + string.Join(", ", Items(task, "dependencies").Select(d => d.GetString()))));
        result.Children.Add(Label("Authority: " + (task.At("authority").Text("autonomy_mode") ?? "Not specified")));
        foreach (var run in Items(detail, "runs")) result.Children.Add(Label($"{run.Text("run_id")} · {run.Text("status")}"));
        if (task.Text("plan_id") is { Length: > 0 } planId && Allows(TasksContract.Plans, "plans.get"))
            result.Children.Add(Button("View plan", () => { plan = planId; tab.SelectedIndex = 1; }));
        if (task.Text("session_id") is { Length: > 0 } session && Allows(TasksContract.Boards, "board.get"))
            result.Children.Add(Button("View board", () => { board = session; tab.SelectedIndex = 3; }));
        if (task.Text("session_id") is { Length: > 0 } parent && Allows(TasksContract.Subagents, "subagents.list"))
            result.Children.Add(Button("View subagents", () => { subagentParent = parent; tab.SelectedIndex = 2; }));
        if ((state is "pending" or "planned" or "ready" or "blocked") && string.IsNullOrEmpty(task.Text("current_run_id")) && (Offline || Allows(TasksContract.Edit, "tasks.update")))
            result.Children.Add(Button("Edit task…", () => _ = Edit(task)));
        if ((state is "pending" or "planned" or "ready" or "blocked" or "failed") && Allows(TasksContract.Actions, "tasks.resume"))
            result.Children.Add(Button("Resume task", () => Mutate(TasksContract.Actions, "tasks.resume", new { task_id = id })));
        if ((state is not ("completed" or "cancelled")) && Allows(TasksContract.Actions, "tasks.cancel"))
            result.Children.Add(Button("Cancel task…", async () => {
                if (await Confirm(new ContentDialog { Title = "Cancel this task?", PrimaryButtonText = "Cancel Task", CloseButtonText = "Keep Task" }))
                    Mutate(TasksContract.Actions, "tasks.cancel", new { task_id = id });
            }));
    }

    private async Task SteerSubagent(string parent, string run, int generation, int epoch)
    {
        if (busy || !Allows(TasksContract.SubagentControls, "subagents.steer")) return;
        var text = new TextBox { Header = "Steering message", AcceptsReturn = true, TextWrapping = TextWrapping.Wrap };
        var urgent = new CheckBox { Content = "Urgent", IsChecked = true };
        var fields = new StackPanel { Spacing = 8 };
        fields.Children.Add(text);
        fields.Children.Add(urgent);
        var prompt = new ContentDialog { Title = "Steer subagent", Content = fields, PrimaryButtonText = "Send",
            CloseButtonText = "Cancel", IsPrimaryButtonEnabled = false };
        text.TextChanged += (_, _) => prompt.IsPrimaryButtonEnabled =
            !string.IsNullOrWhiteSpace(text.Text) && System.Text.Encoding.UTF8.GetByteCount(text.Text) <= 65536;
        if (!await Confirm(prompt)) return;
        SubagentAction("subagents.steer", "queued", run, parent, epoch, new { parent_session_id = parent, run_id = run,
            generation, text = text.Text, priority = urgent.IsChecked == true ? "urgent" : "normal" });
    }

    private void SubagentAction(string method, string flag, string run, string parent, int epoch, object args) => _ = Run(async () =>
    {
        if (epoch != selectionEpoch || tab.SelectedIndex != 2 || subagentParent != parent) return;
        var reply = await Call(TasksContract.SubagentControls, method, args);
        if (reply.Text("run_id") != run || reply.At(flag).ValueKind != JsonValueKind.True)
            throw new GatewayException("protocol");
        if (Current) Invalidate();
    });

    private async Task<StackPanel> NativeBoardCard(JsonElement widget, string session, int epoch, long revision)
    {
        const string read = "board.data.read", act = "board.action", grant = "board.widget.grant";
        var descriptor = widget.At("nativeDescriptor");
        var card = new StackPanel { Spacing = 6, Padding = new Thickness(12) };
        card.Children.Add(Label(widget.Text("title") ?? widget.Text("name") ?? "Plugin widget"));
        if (descriptor.Text("description") is { Length: > 0 } description) card.Children.Add(Label(description));
        var state = widget.Text("grantState");
        var ticket = state == "granted" ? widget.Text("viewTicket") : null;
        bool CurrentCard() => Current && epoch == selectionEpoch && revision == context.TasksRevision;
        var bindings = Items(descriptor, "dataBindings").Where(i => i.ValueKind == JsonValueKind.String).ToArray();
        var actions = Items(descriptor, "actionVerbs").Where(i => i.ValueKind == JsonValueKind.String).ToArray();
        if (ticket is null && (bindings.Length != 0 || actions.Length != 0))
            card.Children.Add(Label(state == "rejected" ? "Access was denied or revoked." : "This widget requires approval."));
        if (ticket is not null && bindings.Length != 0)
        {
            if (!Allows(TasksContract.BoardData, read))
                card.Children.Add(Label("Bound data is unavailable with the current permissions or daemon."));
            else foreach (var id in bindings)
            {
                if (!CurrentCard()) return card;
                string bindingId = id.GetString()!;
                try
                {
                    var value = NativeBoardContract.BindingText(await Call(TasksContract.BoardData, read, new { ticket, bindingId }));
                    if (!CurrentCard()) return card;
                    card.Children.Add(Label($"{bindingId}: {value ?? "No binding result"}"));
                }
                catch (GatewayException ex)
                {
                    if (!CurrentCard()) return card;
                    card.Children.Add(Label($"{bindingId}: " + (ex.IsPermissionDenial ? "Access denied." : "Could not read binding.")));
                }
            }
        }
        bool canAct = Allows(TasksContract.BoardAction, act);
        if (actions.Length != 0 && !canAct)
            card.Children.Add(Label("Actions are unavailable with the current permissions or daemon."));
        foreach (var id in actions)
        {
            string action = id.GetString()!;
            var parameters = NativeBoardContract.ActionParameters(widget, action);
            var button = Button(action, () => {
                if (parameters is not null && CurrentCard() && Allows(TasksContract.BoardAction, act))
                    Mutate(TasksContract.BoardAction, act, parameters);
            });
            button.IsEnabled = parameters is not null && canAct;
            card.Children.Add(button);
        }
        if ((state is "pending" or "granted") && widget.Text("name") is { Length: > 0 } name &&
            widget.Text("instanceId") is { Length: > 0 } instance && widget.At("revision") is { ValueKind: JsonValueKind.Number } number && number.TryGetInt32(out var widgetRevision))
        {
            bool revoke = state == "granted";
            string caption = revoke ? "Revoke access" : "Review access";
            var button = Button(caption, async () => {
                if (!CurrentCard() || busy || !Allows(TasksContract.BoardGrant, grant)) return;
                var prompt = new ContentDialog {
                    Title = revoke ? "Revoke widget access?" : "Allow widget access?",
                    Content = Label(string.Join("\n", Items(widget, "declaredSummary")
                        .Where(i => i.ValueKind == JsonValueKind.String).Select(i => i.GetString()))),
                    PrimaryButtonText = revoke ? "Revoke access" : "Grant access", CloseButtonText = "Cancel"
                };
                if (await Confirm(prompt) && CurrentCard())
                    Mutate(TasksContract.BoardGrant, grant, new { sessionKey = session, name, instance_id = instance,
                        revision = widgetRevision, decision = revoke ? "rejected" : "granted" });
            });
            button.IsEnabled = Allows(TasksContract.BoardGrant, grant);
            card.Children.Add(button);
            if (!button.IsEnabled) card.Children.Add(Label("Only an operator with approval permission can change access."));
        }
        return card;
    }

    private async Task<bool> Confirm(ContentDialog prompt)
    {
        if (!Active || dialog is not null || Content.XamlRoot is null) return false;
        var epoch = selectionEpoch;
        dialog = prompt;
        prompt.XamlRoot = Content.XamlRoot;
        try { return await prompt.ShowAsync() == ContentDialogResult.Primary && Active && epoch == selectionEpoch; }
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
            if (!Active) return;
            await Load();
            if (state == "pending") status.Text = "Task edit saved for review. Nothing was submitted.";
        });
    }

    private void Mutate(string feature, string method, object args) => _ = Run(async () =>
    {
        await Call(feature, method, args);
        if (Current) await Load();
    });
}
