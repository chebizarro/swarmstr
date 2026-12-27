using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Automation;

namespace Metiq.App;

internal sealed class TenancyPage : IDisposable
{
    private readonly DaemonContext context;
    private readonly IOperatorConnection owner;
    private readonly WorkspaceState workspace;
    private readonly Destination destination;
    private readonly long epoch;
    private readonly Action<string, string> open;
    private readonly CancellationTokenSource lifetime = new();
    private readonly CancellationToken cancel;
    private readonly TextBlock status = Text("");
    private readonly StackPanel items = new() { Spacing = 8 };
    private bool busy;
    private ContentDialog? roleDialog;
    public StackPanel Content { get; } = new() { Spacing = 8 };

    public TenancyPage(DaemonContext context, IOperatorConnection owner, WorkspaceState workspace, Action<string, string> open)
    {
        this.context = context; this.owner = owner; this.workspace = workspace; this.open = open;
        destination = workspace.Destination; epoch = workspace.PresentationRevision;
        cancel = lifetime.Token;
        Content.Children.Add(status);
        Content.Children.Add(items);
        Button refresh = new() { Content = "Refresh" };
        refresh.Click += async (_, _) => await Refresh();
        Content.Children.Add(refresh);
    }

    public bool Current => !cancel.IsCancellationRequested && workspace.Context == context &&
        workspace.PresentationRevision == epoch && context.Connection == owner && context.Status == "ready";
    public void Dispose() { lifetime.Cancel(); roleDialog?.Hide(); lifetime.Dispose(); }
    private static TextBlock Text(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap };
    private static JsonElement Field(JsonElement parent, string name) => parent.TryObjectProperty(name, out var value) ? value : default;
    private bool Allowed(string feature, string method) => Tenancy.Availability(owner, feature, method) == ManagementAvailability.Available;
    private Task<JsonElement> Call(string feature, string method, object parameters) =>
        Tenancy.CallAsync(context, owner, feature, method, parameters, cancel);

    public async Task Refresh() => await Run(Read);

    private async Task Run(Func<Task> operation)
    {
        if (!Current || busy) return;
        busy = true;
        items.IsHitTestVisible = false;
        status.Text = "Loading…";
        try { await operation(); if (Current) status.Text = ""; }
        catch (GatewayException error) { if (Current) status.Text = error.IsPermissionDenial || error.Code == "denied" ? "The daemon denied access." : "The operation could not be confirmed."; }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { }
        finally { busy = false; items.IsHitTestVisible = true; }
    }

    private async Task Read()
    {
        items.Children.Clear();
        if (Allowed(Tenancy.Badge, "users.self"))
        {
            var self = Field(await Call(Tenancy.Badge, "users.self", new { }), "profile");
            if (!Current) return;
            if (self.Text("id") is not { Length: > 0 } id) throw new GatewayException("protocol");
            items.Children.Add(Text($"Signed in as {self.Text("displayName") ?? id} · {self.Text("role") ?? "No role"}"));
            items.Children.Add(Text("Effective scopes: " + string.Join(", ", owner.ManagementGrant!.Scopes.Order())));
        }
        else items.Children.Add(Text("User identity unavailable."));
        if (!Allowed(Tenancy.Roles, "users.list")) return;
        var users = Field(await Call(Tenancy.Roles, "users.list", new { }), "profiles");
        if (!Current) return;
        if (users.ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
        items.Children.Add(Text("Roles limit permissions. Use separate daemons and state directories to isolate mutually untrusted users."));
        if (users.GetArrayLength() == 0) items.Children.Add(Text("No users."));
        foreach (var user in users.EnumerateArray())
        {
            if (user.Text("id") is not { Length: > 0 } id) continue;
            string name = user.Text("displayName") ?? id;
            var edit = new Button { Content = "Edit role…" };
            AutomationProperties.SetName(edit, $"Edit role for {name}");
            items.Children.Add(Text($"{name} · {user.Text("role") ?? "No role"}"));
            items.Children.Add(edit);
            edit.Click += async (_, _) => await Run(async () =>
            {
                var role = new TextBox { Header = "Configured role name" };
                var dialog = new ContentDialog { Title = $"Set role for {name}", XamlRoot = Content.XamlRoot,
                    PrimaryButtonText = "Save", SecondaryButtonText = "Clear role", CloseButtonText = "Cancel", Content = role,
                    IsPrimaryButtonEnabled = false };
                role.TextChanged += (_, _) => dialog.IsPrimaryButtonEnabled = !string.IsNullOrWhiteSpace(role.Text);
                roleDialog = dialog;
                ContentDialogResult result;
                try { result = await dialog.ShowAsync(); }
                finally { roleDialog = null; }
                if (!Current || result == ContentDialogResult.None) return;
                var reply = await Call(Tenancy.Roles, "users.setRole", new { profileId = id, role = result == ContentDialogResult.Primary ? role.Text.Trim() : null });
                if (Field(reply, "profile").Text("id") != id) throw new GatewayException("protocol");
                if (Current) await Read();
            });
        }
    }

    internal bool CanCreateSession => Current && destination.Section == Route.Chat &&
        Allowed(Tenancy.Agents, "agents.list") && Allowed(Tenancy.Picker, "sessions.create");

    internal async Task<string?> NewSessionAsync(XamlRoot root, Func<bool> canShowDialog)
    {
        if (!CanCreateSession || busy || roleDialog is not null || !canShowDialog()) return null;
        busy = true;
        try
        {
            var rows = Field(await Call(Tenancy.Agents, "agents.list", new { }), "agents");
            if (!CanCreateSession || !canShowDialog()) return null;
            if (rows.ValueKind != JsonValueKind.Array) throw new GatewayException("protocol");
            var agents = rows.EnumerateArray().Where(r => !string.IsNullOrEmpty(r.Text("agent_id")))
                .Select(r => new Agent(r.Text("agent_id")!, r.Text("name"))).DistinctBy(r => r.Id).ToArray();
            var choices = new ComboBox { Header = "Agent", ItemsSource = agents, HorizontalAlignment = HorizontalAlignment.Stretch };
            choices.SelectedItem = agents.FirstOrDefault(agent => agent.Id == workspace.NewSessionAgent)
                ?? (agents.Length == 1 ? agents[0] : null);
            var filter = new TextBox { Header = "Filter agents", PlaceholderText = "Name or ID" };
            var content = new StackPanel { Spacing = ShellStyle.SectionSpacing, Children = {
                Text(agents.Length == 0 ? "No agents are available for this daemon." : "Choose the agent for this session."), filter, choices
            } };
            var dialog = new ContentDialog { Title = "New session", Content = content, XamlRoot = root,
                PrimaryButtonText = "Create session", CloseButtonText = "Cancel", DefaultButton = ContentDialogButton.Primary,
                IsPrimaryButtonEnabled = choices.SelectedItem is Agent };
            choices.SelectionChanged += (_, _) => dialog.IsPrimaryButtonEnabled = choices.SelectedItem is Agent;
            filter.TextChanged += (_, _) =>
            {
                var previous = choices.SelectedItem as Agent;
                var query = filter.Text.Trim();
                var matching = agents.Where(agent => agent.ToString().Contains(query, StringComparison.OrdinalIgnoreCase)).ToArray();
                choices.ItemsSource = matching;
                choices.SelectedItem = previous is not null && matching.Contains(previous) ? previous :
                    matching.Length == 1 ? matching[0] : null;
            };
            roleDialog = dialog;
            if (await dialog.ShowAsync() != ContentDialogResult.Primary || !CanCreateSession || choices.SelectedItem is not Agent agent)
                return null;
            roleDialog = null;
            var key = Guid.NewGuid().ToString("D");
            var result = await Call(Tenancy.Picker, "sessions.create", new { key, agentId = agent.Id });
            if (!Current) return null;
            if (Field(result, "created").ValueKind != JsonValueKind.True || result.Text("key") != key)
                throw new GatewayException("protocol");
            workspace.NewSessionAgent = agent.Id;
            open(key, agent.Id);
            return null;
        }
        catch (GatewayException error) { return Current ? Management.ErrorText(error) : null; }
        catch (System.Runtime.InteropServices.COMException) { return Current ? "Close the open dialog before creating a session." : null; }
        catch (OperationCanceledException) when (cancel.IsCancellationRequested) { return null; }
        finally { roleDialog = null; busy = false; }
    }

    private sealed record Agent(string Id, string? Name)
    {
        public override string ToString() => string.IsNullOrEmpty(Name) ? Id : $"{Name} ({Id})";
    }
}
