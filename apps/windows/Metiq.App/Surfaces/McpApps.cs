using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Metiq.App.Gateway;

namespace Metiq.App;

internal sealed class McpApps(DaemonContext? context, IOperatorConnection? connection, Func<bool> matches) : IDisposable
{
    private const string Read = DesktopContract.Feature.Feature_mcp_app_read;
    private const string Interactive = DesktopContract.Feature.Feature_mcp_app_interactive;
    private const string ViewMethod = DesktopContract.Method.Method_mcp_app_view;
    private readonly StackPanel rows = new() { Spacing = 6 };
    private readonly StackPanel document = new() { Spacing = 6 };
    private readonly TextBlock status = new() { TextWrapping = TextWrapping.Wrap };
    private string[] ids = [];
    private CancellationTokenSource? open;
    private WebComponentHost? host;

    private bool Allowed(string feature, string method) => matches() &&
        Capabilities.Availability(connection, feature, method) == ManagementAvailability.Available;

    internal UIElement Build()
    {
        var content = new StackPanel { Spacing = 8 };
        content.Children.Add(new TextBlock { Text = "MCP Apps" });
        if (DesktopContract.Features[Read].PlatformExceptions.ContainsKey("windows"))
        {
            content.Children.Add(new TextBlock { Text = "MCP app views are unavailable on this platform.", TextWrapping = TextWrapping.Wrap });
            return content;
        }
        content.Children.Add(rows);
        content.Children.Add(status);
        content.Children.Add(document);
        Update();
        return content;
    }

    internal void Update()
    {
        var references = !WebComponentHost.EngineAvailable || !Allowed(Read, ViewMethod) ? [] :
            context!.McpApps.Where(app => Expiry(app) > DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()).ToArray();
        var current = references.Select(app => app.Text("viewId")!).ToArray();
        if (ids.SequenceEqual(current)) return;
        ids = current;
        rows.Children.Clear();
        foreach (var app in references)
        {
            var button = new Button { Content = $"Open MCP App: {app.Text("serverName")} / {app.Text("toolName")}" };
            button.Click += async (_, _) => await Open(app);
            rows.Children.Add(button);
        }
    }

    private static JsonElement At(JsonElement value, string key) =>
        value.ValueKind == JsonValueKind.Object && value.TryGetProperty(key, out var field) ? field : default;
    private static long Expiry(JsonElement value) => At(value, "expiresAtMs") is { ValueKind: JsonValueKind.Number } field &&
        field.TryGetInt64(out long ms) ? ms : 0;

    private async Task Close(string message = "")
    {
        var cancellation = open;
        open = null;
        cancellation?.Cancel();
        cancellation?.Dispose();
        document.Children.Clear();
        status.Text = message;
        var closing = host;
        host = null;
        if (closing is not null) await closing.DisposeAsync();
    }

    internal static Func<WebComponentBridge.Request, Task<JsonElement?>> CreateBridge(JsonElement loaded,
        string sessionKey, string viewId, Func<bool> Current, Func<string, string, bool> Allowed,
        Func<string, string, Dictionary<string, object>, Task<JsonElement>> call)
    {
        int phase = 0;
        bool canCall = At(loaded, "messageSupported").ValueKind == JsonValueKind.True;
        bool canUpdate = At(loaded, "updateModelContextSupported").ValueKind == JsonValueKind.True;
        return async request =>
        {
            JsonElement Ok(object result) => JsonSerializer.SerializeToElement(new { jsonrpc = "2.0", id = request.Id, result });
            JsonElement? Fail(string message) => request.Id.ValueKind == JsonValueKind.Undefined ? null :
                JsonSerializer.SerializeToElement(new { jsonrpc = "2.0", id = request.Id, error = new { code = -32000, message } });
            if (!Current()) return Fail("View is unavailable or expired");
            switch (request.Verb)
            {
                case WebComponentBridge.Verb.Initialize:
                    if (phase != 0 || request.Params.Text("protocolVersion") != "2026-01-26") return Fail("Unsupported MCP Apps initialization");
                    phase = 1;
                    var hostCapabilities = new Dictionary<string, object> { ["serverResources"] = new {} };
                    if (canCall && Allowed(Interactive, DesktopContract.Method.Method_mcp_app_callTool)) hostCapabilities["serverTools"] = new {};
                    if (canUpdate && Allowed(Interactive, DesktopContract.Method.Method_mcp_app_updateModelContext)) hostCapabilities["updateModelContext"] = new {};
                    return Ok(new { protocolVersion = "2026-01-26", hostInfo = new { name = "Metiq", version = "1.0.0" }, hostCapabilities, hostContext = new {} });
                case WebComponentBridge.Verb.Initialized:
                    if (phase != 1) return null;
                    phase = 2;
                    var input = At(loaded, "toolInput");
                    var result = At(loaded, "toolResultPayload");
                    return JsonSerializer.SerializeToElement(new object[] {
                        new { jsonrpc = "2.0", method = "ui/notifications/tool-input", @params = new { arguments = input.ValueKind == JsonValueKind.Object ? input : JsonSerializer.SerializeToElement(new {}) } },
                        new { jsonrpc = "2.0", method = "ui/notifications/tool-result", @params = result.ValueKind == JsonValueKind.Object ? result : JsonSerializer.SerializeToElement(new { content = new[] { new { type = "text", text = loaded.Text("toolResult") ?? "" } }, isError = false }) }
                    });
            }
            if (phase != 2) return Fail("MCP App is not initialized");
            var parameters = new Dictionary<string, object> { ["sessionKey"] = sessionKey, ["viewId"] = viewId };
            void Add(string target, string source)
            {
                var value = At(request.Params, source);
                if (value.ValueKind != JsonValueKind.Undefined) parameters[target] = value;
            }
            string? method = request.Verb switch
            {
                WebComponentBridge.Verb.ListTools => DesktopContract.Method.Method_mcp_app_listTools,
                WebComponentBridge.Verb.ListResources => DesktopContract.Method.Method_mcp_app_listResources,
                WebComponentBridge.Verb.ListTemplates => DesktopContract.Method.Method_mcp_app_listResourceTemplates,
                WebComponentBridge.Verb.ReadResource => DesktopContract.Method.Method_mcp_app_readResource,
                WebComponentBridge.Verb.CallTool => DesktopContract.Method.Method_mcp_app_callTool,
                WebComponentBridge.Verb.UpdateContext => DesktopContract.Method.Method_mcp_app_updateModelContext,
                _ => null
            };
            if (method is null) return Fail("Unsupported request");
            if (request.Verb == WebComponentBridge.Verb.CallTool && !canCall || request.Verb == WebComponentBridge.Verb.UpdateContext && !canUpdate)
                return Fail("View is read-only");
            if (!Allowed(request.Feature, method)) return Fail("Permission denied");
            Add("cursor", "cursor"); Add("uri", "uri"); Add("toolName", "name"); Add("arguments", "arguments");
            if (At(request.Params, "structuredContent").ValueKind == JsonValueKind.Object) parameters["content"] = request.Params;
            else Add("content", "content");
            try
            {
                var result = await call(request.Feature, method, parameters);
                return Current() ? Ok(request.Verb == WebComponentBridge.Verb.UpdateContext ? new {} : result) : null;
            }
            catch (GatewayException e) { return Current() ? Fail(Management.ErrorText(e)) : null; }
        };
    }

    private async Task Open(JsonElement app)
    {
        Task closing = Close("Opening MCP app…");
        var lifetime = new CancellationTokenSource();
        open = lifetime;
        var token = lifetime.Token;
        try
        {
            await closing;
            long expiry = Expiry(app);
            string sessionKey = app.Text("sessionKey")!, viewId = app.Text("viewId")!;
            bool Current() => open == lifetime && expiry > DateTimeOffset.UtcNow.ToUnixTimeMilliseconds() && Allowed(Read, ViewMethod);
            if (!Current()) { if (open == lifetime) await Close("The MCP app view expired or is unavailable."); return; }
            var loaded = await Capabilities.CallAsync(connection!, Read, ViewMethod, new { sessionKey, viewId }, token);
            expiry = Math.Min(expiry, Expiry(loaded));
            if (!Current() || loaded.Text("html") is not { Length: > 0 } html)
            { if (open == lifetime) await Close("MCP app view unavailable or expired."); return; }
            var dispatch = CreateBridge(loaded, sessionKey, viewId, Current, Allowed,
                (feature, method, parameters) => Capabilities.CallAsync(connection!, feature, method, parameters, token));
            bool canCall = At(loaded, "messageSupported").ValueKind == JsonValueKind.True;
            var created = await WebComponentHost.MakeMcpViewAsync(html, _ => Current(), dispatch);
            if (!Current() || created is null)
            {
                if (created is not null) await created.DisposeAsync();
                if (open == lifetime) await Close("The isolated web component could not be opened.");
                return;
            }
            host = created;
            var close = new Button { Content = "Close MCP App" };
            close.Click += async (_, _) => await Close();
            document.Children.Add(close);
            created.View.MinHeight = 260;
            document.Children.Add(created.View);
            status.Text = canCall && Allowed(Interactive, DesktopContract.Method.Method_mcp_app_callTool) ?
                "Tool calls from this app require approval in the inbox." : "This MCP app is read-only.";
            await Task.Delay(TimeSpan.FromMilliseconds(Math.Clamp(expiry - DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(), 0, int.MaxValue)), token);
            if (open == lifetime) await Close("The MCP app view expired.");
        }
        catch (OperationCanceledException) when (token.IsCancellationRequested) { }
        catch (GatewayException e) { if (open == lifetime) await Close(Management.ErrorText(e)); }
    }

    public void Dispose() => _ = Close();
}
