using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;
using Windows.Storage.Pickers;

namespace Metiq.App;

internal sealed class CapabilitiesPage : IDisposable
{
    private readonly DaemonContext? context;
    private readonly IOperatorConnection? connection;
    private readonly long generation;
    private readonly Window window;
    private readonly McpApps mcpApps;
    private readonly CancellationTokenSource lifetime = new();
    private readonly HashSet<string> denied = [];
    private readonly TextBlock feedback = Text("");
    private readonly StackPanel content = new() { Spacing = 10 };
    private readonly StackPanel panels = new() { Spacing = 14 };
    private readonly TextBox pluginId = new() { Header = "Plugin ID" };
    private readonly ComboBox pluginSource = new() { Header = "Plugin source",
        ItemsSource = new[] { "Path on Daemon", "Git Repository" }, SelectedIndex = 0 };
    private readonly TextBox pluginPath = new() { Header = "Plugin path or repository URL" };
    private readonly TextBox slug = new() { Header = "Archive slug" };
    private readonly TextBox server = new() { Header = "Server name" };
    private readonly TextBox endpoint = new() { Header = "Server endpoint" };
    private ContentDialog? confirmation;
    private bool busy, disposed;

    public UIElement Content => content;

    public CapabilitiesPage(DaemonContext? context, Window window)
    {
        this.context = context;
        this.window = window;
        generation = context?.Generation ?? 0;
        connection = Ready(context);
        AutomationProperties.SetLiveSetting(feedback, AutomationLiveSetting.Polite);
        content.Children.Add(feedback);
        mcpApps = new(context, connection, () => Matches(context));
        content.Children.Add(mcpApps.Build());
        content.Children.Add(panels);
    }

    private static IOperatorConnection? Ready(DaemonContext? target) =>
        target?.Status == "ready" ? target.Connection : null;

    public bool Matches(DaemonContext? target) => !disposed && ReferenceEquals(context, target) &&
        generation == (target?.Generation ?? 0) && ReferenceEquals(connection, Ready(target));

    private static TextBlock Text(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap };
    private bool Allowed(string feature, string method) => Matches(context) && !denied.Contains(method) &&
        Capabilities.Availability(connection, feature, method) == ManagementAvailability.Available;

    private Task<JsonElement> Send(string feature, string method, object parameters)
    {
        if (!Allowed(feature, method) || connection is null) throw new GatewayException("unsupported");
        return Capabilities.CallAsync(connection, feature, method, parameters, lifetime.Token);
    }

    private void Action(Panel panel, string title, string feature, string method, Func<object> parameters, string? warning = null)
    {
        Button button = new() { Content = title, IsEnabled = Allowed(feature, method) };
        panel.Children.Add(button);
        button.Click += async (_, _) =>
        {
            if (busy || !Allowed(feature, method)) return;
            object request = parameters();
            await Run(async () =>
            {
                if (warning is not null)
                {
                    if (content.XamlRoot is null) return;
                    confirmation = new ContentDialog
                    {
                        XamlRoot = content.XamlRoot, Title = title, Content = Text(warning),
                        CloseButtonText = "Cancel", PrimaryButtonText = "Continue", DefaultButton = ContentDialogButton.Close
                    };
                    try { if (await confirmation.ShowAsync() != ContentDialogResult.Primary) return; }
                    finally { confirmation = null; }
                }
                var result = await Send(feature, method, request);
                if (!Matches(context)) return;
                if (Property(result, "ok").ValueKind != JsonValueKind.True)
                {
                    feedback.Text = result.Text("message") ?? result.Text("error") ?? "The daemon did not confirm the operation.";
                    return;
                }
                feedback.Text = method switch
                {
                    "plugins.uninstall" => $"Removed. Daemon deletedFiles: {Property(result, "deletedFiles")}. This does not prove the source was preserved.",
                    "mcp.auth.cancel" => $"Daemon authorization state: {result.Text("flowState") ?? "unknown"}.",
                    "plugins.update" => string.Join("\n", Rows(result, "outcomes").Select(row => row.Text("message"))),
                    _ => "The daemon confirmed the operation."
                };
                await Populate();
            }, method, button);
        };
    }

    private async Task Run(Func<Task> task, string? method = null, Button? button = null)
    {
        if (busy || !Matches(context)) return;
        busy = true;
        feedback.Text = "";
        try { await task(); }
        catch (GatewayException e)
        {
            if (!Matches(context)) return;
            if ((e.IsPermissionDenial || e.Code == "denied") && method is not null)
            {
                denied.Add(method);
                if (button is not null) button.IsEnabled = false;
            }
            feedback.Text = Management.ErrorText(e);
        }
        catch (Exception e) when (e is OperationCanceledException or IOException or UnauthorizedAccessException or
            System.Net.WebSockets.WebSocketException or System.Runtime.InteropServices.COMException)
        {
            if (Matches(context)) feedback.Text = "Operation not confirmed. Check the daemon before trying again.";
        }
        finally { busy = false; }
    }

    internal void Update() => mcpApps.Update();
    public Task Refresh() => Run(Populate);
    private void AddCatalog(Panel panel, bool skills)
    {
        string method = skills ? "skills.search" : "plugins.search";
        string read = skills ? "skills-read" : "plugins-read";
        var query = new TextBox { Header = skills ? "Search skills" : "Search plugins" };
        Input(panel, query, read, method);
        var search = new Button { Content = skills ? "Search Skills" : "Search Plugins", IsEnabled = Allowed(read, method) };
        var results = new StackPanel { Spacing = 4 };
        panel.Children.Add(search);
        panel.Children.Add(results);
        search.Click += async (_, _) => await Run(async () =>
        {
            if (!Allowed(read, method)) return;
            results.Children.Clear();
            results.Children.Add(Text("Searching…"));
            JsonElement response;
            try { response = await Send(read, method, new { query = query.Text.Trim(), limit = 20 }); }
            finally { results.Children.Clear(); }
            if (!Matches(context)) return;
            var rows = Rows(response, "results");
            if (!rows.Any()) results.Children.Add(Text("No catalog matches"));
            foreach (var row in rows)
            {
                if (row.Text(skills ? "skillKey" : "id") is not { Length: > 0 } id) continue;
                results.Children.Add(Text(row.Text(skills ? "displayName" : "name") ?? id));
                if (row.Text("description") is { Length: > 0 } description) results.Children.Add(Text(description));
                if (!skills && row.Text("catalogId") == id && row.Text("catalogRevision") is { Length: > 0 } pluginRevision)
                    Action(results, "Install Plugin…", "plugin-catalog-install", "plugins.install",
                        () => new { catalog_id = id, catalog_revision = pluginRevision }, $"Install {id} from the daemon's configured catalog source?");
                if (skills && Property(row, "install").ValueKind == JsonValueKind.Array)
                    foreach (var option in Rows(row, "install"))
                        if (option.Text("id") is { Length: > 0 } optionId && option.Text("catalogRevision") is { Length: > 0 } skillRevision)
                            Action(results, "Install Dependency…", "skill-catalog-install", "skills.install",
                                () => new { skill_key = id, install_id = optionId, catalog_revision = skillRevision },
                                $"Run the daemon's dependency installer {option.Text("label") ?? optionId} for {id}?");
            }
        }, method, search);
    }

    private async Task Populate()
    {
        var fresh = new StackPanel { Spacing = 12 };
        Button refresh = new() { Content = "Refresh", IsEnabled = connection is not null };
        refresh.Click += async (_, _) => await Refresh();
        fresh.Children.Add(refresh);

        var plugins = Section(fresh, "Plugins");
        foreach (var p in await Read(plugins, "plugins-read", "plugins.list", "plugins"))
        {
            if (p.Text("id") is not { } id) continue;
            plugins.Children.Add(Text($"{p.Text("name") ?? id} · {p.Text("status") ?? id}"));
            var enabled = Property(p, "enabled").ValueKind;
            if (enabled is JsonValueKind.True or JsonValueKind.False)
                Action(plugins, enabled == JsonValueKind.True ? "Disable…" : "Enable", "plugins-edit", "plugins.setEnabled",
                    () => new { pluginId = id, enabled = enabled == JsonValueKind.False },
                    enabled == JsonValueKind.True ? "Disabling this plugin may interrupt its tools." : null);
            Action(plugins, "Update", "plugins-edit", "plugins.update", () => new { plugin_ids = new[] { id } });
            Action(plugins, "Remove…", "plugins-edit", "plugins.uninstall", () => new { plugin_id = id },
                "The daemon can delete local plugin sources even if it reports otherwise. Back up the source before removal.");
        }
        AddCatalog(plugins, skills: false);
        Input(plugins, pluginId, "plugins-edit", "plugins.install");
        Input(plugins, pluginSource, "plugins-edit", "plugins.install");
        Input(plugins, pluginPath, "plugins-edit", "plugins.install");
        Action(plugins, "Install Plugin…", "plugins-edit", "plugins.install",
            () => new { plugin_id = pluginId.Text.Trim(), install = pluginSource.SelectedIndex == 1
                ? new Dictionary<string, string> { ["source"] = "git", ["url"] = pluginPath.Text.Trim() }
                : new Dictionary<string, string> { ["source"] = "path", ["sourcePath"] = pluginPath.Text.Trim() } },
            "Install only plugins from a source you trust. This can replace an existing install.");
        Action(plugins, "Reload Plugins", "plugins-edit", "plugins.refresh", () => new { });

        var descriptors = Section(fresh, "Plugin Descriptors");
        foreach (var item in await Read(descriptors, "plugins-read", "plugins.uiDescriptors", "descriptors"))
        {
            if (Capabilities.Presentation(item) is not { } layout || item.Text("id") is not { } id) continue;
            var title = item.Text("title") ?? id;
            var description = item.Text("description") ?? "";
            if (layout == "Card")
                descriptors.Children.Add(new Expander { Header = title, Content = Text(description), IsExpanded = true });
            else if (layout == "Full Bleed")
            {
                descriptors.Children.Add(new TextBlock { Text = title, FontSize = 16 });
                descriptors.Children.Add(Text(description));
            }
            else descriptors.Children.Add(Text($"{title} — {description}"));
        }

        var skills = Section(fresh, "Skills");
        foreach (var skill in await Read(skills, "skills-read", "skills.status", "skills"))
        {
            if (skill.Text("skillKey") is not { } key || skill.Text("name") is not { } name) continue;
            skills.Children.Add(Text($"{name} · {skill.Text("status")}"));
            var disabled = Property(skill, "disabled").ValueKind;
            if (disabled is JsonValueKind.True or JsonValueKind.False)
                Action(skills, disabled == JsonValueKind.True ? "Enable" : "Disable…", "skills-edit", "skills.update",
                    () => new { skill_key = key, enabled = disabled == JsonValueKind.True },
                    disabled == JsonValueKind.False ? "Disabling this skill may interrupt workflows." : null);
            if (Property(skill, "install").ValueKind == JsonValueKind.Array)
                foreach (var option in Rows(skill, "install"))
                    if (option.Text("id") is { } install)
                        Action(skills, option.Text("label") ?? "Install Dependency…", "skills-edit", "skills.install",
                            () => new { name, install_id = install }, "The daemon will run the selected dependency installer.");
        }
        AddCatalog(skills, skills: true);
        Input(skills, slug, "skills-upload", "skills.upload.begin");
        Button upload = new() { Content = "Upload Skill Archive…", IsEnabled = Allowed("skills-upload", "skills.upload.begin") };
        upload.Click += async (_, _) => await Run(Upload, "skills.upload.begin", upload);
        skills.Children.Add(upload);

        var mcp = Section(fresh, "MCP Servers");
        foreach (var row in await Read(mcp, "mcp-read", "mcp.list", "servers"))
        {
            if (row.Text("name") is not { } name) continue;
            mcp.Children.Add(Text($"{name} · {row.Text("state") ?? "Configured"}"));
            Action(mcp, "Test", "mcp-edit", "mcp.test", () => new { server = name });
            Action(mcp, "Reconnect", "mcp-edit", "mcp.reconnect", () => new { server = name });
            Action(mcp, "Remove…", "mcp-edit", "mcp.remove", () => new { server = name },
                "This removes the server configuration from the daemon.");
            if (Property(row, "oauth_configured").ValueKind == JsonValueKind.True)
            {
                var expected = Property(row, "oauth").Text("authorize_url");
                if (context?.Profile.Transport == "local" && expected is not null)
                {
                    Button authorize = new() { Content = "Authorize in Browser", IsEnabled = Allowed("mcp-oauth", "mcp.auth.start") };
                    authorize.Click += async (_, _) => await Run(() => Authorize(name, expected), "mcp.auth.start", authorize);
                    mcp.Children.Add(authorize);
                }
                else mcp.Children.Add(Text("Browser authorization is available only for a local daemon."));
            }
        }
        Input(mcp, server, "mcp-edit", "mcp.put");
        Input(mcp, endpoint, "mcp-edit", "mcp.put");
        Action(mcp, "Save HTTP Server…", "mcp-edit", "mcp.put",
            () => new { server = server.Text.Trim(), config = new { type = "http", url = endpoint.Text.Trim() } },
            "This saves the endpoint on the daemon and can replace an existing server with the same name.");
        var authorization = Section(fresh, "MCP Authorization");
        foreach (var row in await Read(authorization, "mcp-oauth", "mcp.authStatus", "servers"))
        {
            if (row.Text("serverName") is not { } name) continue;
            var flowState = row.Text("flowState");
            authorization.Children.Add(Text($"{name} · {flowState ?? row.Text("state") ?? "Unknown"}"));
            if (row.Text("state") == "authorized" && flowState != "pending")
            {
                Action(authorization, "Refresh Credential", "mcp-oauth", "mcp.auth.refresh", () => new { server = name });
                Action(authorization, "Clear Credential…", "mcp-oauth", "mcp.auth.clear", () => new { server = name },
                    "This removes the daemon's saved credential for this server.");
            }
            if (Capabilities.CancelAuthorizationTarget(row) is { } target)
                Action(authorization, "Cancel Authorization", "mcp-oauth", "mcp.auth.cancel",
                    () => new { server = target.Server, flowId = target.FlowId });
        }
        if (!Matches(context)) return;
        panels.Children.Clear();
        panels.Children.Add(fresh);
    }

    private void Input(Panel panel, Control input, string feature, string method)
    {
        if (input.Parent is Panel previous) previous.Children.Remove(input);
        input.IsEnabled = Allowed(feature, method);
        panel.Children.Add(input);
    }

    private static StackPanel Section(Panel parent, string text)
    {
        var panel = new StackPanel { Spacing = 6 };
        var title = Text(text);
        title.FontSize = 17;
        AutomationProperties.SetHeadingLevel(title, AutomationHeadingLevel.Level2);
        panel.Children.Add(title);
        parent.Children.Add(panel);
        return panel;
    }

    private async Task<JsonElement[]> Read(Panel panel, string feature, string method, string key)
    {
        var availability = Capabilities.Availability(connection, feature, method);
        if (!Allowed(feature, method))
        {
            panel.Children.Add(Text(availability == ManagementAvailability.Denied || denied.Contains(method)
                ? "Permission denied." : "Unavailable on this daemon build."));
            return [];
        }
        try
        {
            var rows = Rows(await Send(feature, method, new { }), key);
            if (rows.Length == 0) panel.Children.Add(Text("No entries"));
            return rows;
        }
        catch (GatewayException e)
        {
            if (e.IsPermissionDenial || e.Code == "denied") denied.Add(method);
            panel.Children.Add(Text(Management.ErrorText(e)));
            return [];
        }
    }

    private static JsonElement Property(JsonElement item, string key) =>
        item.TryObjectProperty(key, out var value) ? value : default;

    private static JsonElement[] Rows(JsonElement result, string key) =>
        Property(result, key) is { ValueKind: JsonValueKind.Array } array ? array.EnumerateArray().ToArray() :
            throw new GatewayException("protocol");

    private async Task Authorize(string server, string expected)
    {
        const string feature = "mcp-oauth";
        if (context?.Profile.Transport != "local" || Capabilities.AuthorizationUrl(expected, expected) is null)
        {
            feedback.Text = "The authorization descriptor does not contain a valid HTTPS origin.";
            return;
        }
        var result = await Send(feature, "mcp.auth.start", new { server });
        if (!Matches(context)) return;
        if (Property(result, "ok").ValueKind != JsonValueKind.True || result.Text("server") != server ||
            result.Text("flowId") is not { Length: > 0 } flowId)
            throw new GatewayException("protocol");
        if (Capabilities.AuthorizationUrl(result.Text("authorize_url"), expected) is not { } uri)
        {
            try { _ = await Send(feature, "mcp.auth.cancel", new { server, flowId }); }
            catch (GatewayException) { /* An authoritative status read still exposes a pending flow. */ }
            if (!Matches(context)) return;
            feedback.Text = "The authorization URL failed validation. No browser was opened.";
        }
        else
        {
            bool launched = await Windows.System.Launcher.LaunchUriAsync(uri);
            if (!Matches(context)) return;
            feedback.Text = launched ? "Continue in the browser, then refresh authorization status." :
                "The browser did not open. Cancel authorization or check its status.";
        }
        await Populate();
    }

    private async Task Upload()
    {
        var name = slug.Text.Trim();
        if (name.Length == 0) { feedback.Text = "Enter an archive slug."; return; }
        FileOpenPicker picker = new();
        WinRT.Interop.InitializeWithWindow.Initialize(picker, WinRT.Interop.WindowNative.GetWindowHandle(window));
        picker.FileTypeFilter.Add(".zip");
        picker.FileTypeFilter.Add(".tgz");
        picker.FileTypeFilter.Add(".gz");
        var file = await picker.PickSingleFileAsync();
        if (file is null || !Matches(context)) return;
        using var stream = await file.OpenStreamForReadAsync();
        var blocked = await Capabilities.UploadAsync(stream, name,
            (method, parameters) => Send("skills-upload", method, parameters), lifetime.Token);
        if (Matches(context)) feedback.Text = $"Archive staged and scanned, not installed. Blocked findings: {blocked}.";
    }

    public void Dispose()
    {
        if (disposed) return;
        disposed = true;
        confirmation?.Hide();
        lifetime.Cancel();
        lifetime.Dispose();
        mcpApps.Dispose();
    }
}
