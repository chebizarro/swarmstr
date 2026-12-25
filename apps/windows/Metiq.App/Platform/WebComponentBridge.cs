using System.Text.Json;
using System.Text;

namespace Metiq.App;

internal static class WebComponentBridge
{
    internal enum Kind { Board, Mcp }
    internal enum Verb { AuthorizePrompt, ReadBinding, Action, Event, Initialize, Initialized,
        ListTools, CallTool, ListResources, ListTemplates, ReadResource, UpdateContext }

    internal sealed record Request(Verb Verb, JsonElement Id, JsonElement Params)
    {
        public string Feature => Verb switch
        {
            Verb.AuthorizePrompt or Verb.ReadBinding or Verb.Action or Verb.Event => "board-frame",
            Verb.CallTool or Verb.UpdateContext => "mcp-app-interactive",
            _ => "mcp-app-read"
        };
    }

    internal static Request? Decode(Kind kind, string json)
    {
        if (json.Length > 65536 || Encoding.UTF8.GetByteCount(json) > 65536) return null;
        try
        {
            using var document = JsonDocument.Parse(json, new() { MaxDepth = 32 });
            var root = document.RootElement;
            if (!Unique(root) || !String(root, "method", out var method)) return null;
            root.TryGetProperty("id", out var id);
            root.TryGetProperty("params", out var parameters);
            if (parameters.ValueKind is not (JsonValueKind.Undefined or JsonValueKind.Object)) return null;
            var empty = parameters.ValueKind == JsonValueKind.Undefined || !parameters.EnumerateObject().Any();
            Verb? verb;
            if (kind == Kind.Board)
            {
                if (!Fields(root, ["source", "type", "id", "method", "params"], []) ||
                    !String(root, "source", out var source) || source != "metiq-board-widget" ||
                    !String(root, "type", out var type) || type != "request" || id.ValueKind != JsonValueKind.String ||
                    id.GetString()!.Length is 0 or > 128) return null;
                verb = method switch
                {
                    "prompt.authorize" when empty => Verb.AuthorizePrompt,
                    "data.read" when Fields(parameters, ["bindingId"], ["params"]) &&
                        String(parameters, "bindingId", out _) && OptionalObject(parameters, "params") => Verb.ReadBinding,
                    "action" when Fields(parameters, ["action"], ["jobId", "params"]) && String(parameters, "action", out _) &&
                        OptionalObject(parameters, "params") && (!parameters.TryGetProperty("jobId", out _) ||
                        String(parameters, "jobId", out _)) => Verb.Action,
                    "event" when Fields(parameters, ["payload"], []) => Verb.Event,
                    _ => null
                };
            }
            else
            {
                if (!Fields(root, ["jsonrpc", "method"], ["id", "params"]) ||
                    !String(root, "jsonrpc", out var version) || version != "2.0") return null;
                if (method == "ui/notifications/initialized")
                    return id.ValueKind == JsonValueKind.Undefined && empty ? new(Verb.Initialized, default, default) : null;
                if (id.ValueKind == JsonValueKind.String ? id.GetString()!.Length is 0 or > 4096 :
                    id.ValueKind != JsonValueKind.Number || !id.TryGetInt64(out var number) ||
                    number is < -9007199254740991 or > 9007199254740991) return null;
                bool list = empty || (Fields(parameters, ["cursor"], []) && String(parameters, "cursor", out _));
                verb = method switch
                {
                    "ui/initialize" when Fields(parameters, ["appInfo", "appCapabilities", "protocolVersion"], []) &&
                        String(parameters, "protocolVersion", out _) && parameters.GetProperty("appCapabilities").ValueKind == JsonValueKind.Object &&
                        Fields(parameters.GetProperty("appInfo"), ["name", "version"], []) &&
                        String(parameters.GetProperty("appInfo"), "name", out _) &&
                        String(parameters.GetProperty("appInfo"), "version", out _) => Verb.Initialize,
                    "tools/list" when list => Verb.ListTools,
                    "resources/list" when list => Verb.ListResources,
                    "resources/templates/list" when list => Verb.ListTemplates,
                    "resources/read" when Fields(parameters, ["uri"], []) && String(parameters, "uri", out _) => Verb.ReadResource,
                    "tools/call" when Fields(parameters, ["name"], ["arguments"]) && String(parameters, "name", out _) &&
                        OptionalObject(parameters, "arguments") => Verb.CallTool,
                    "ui/update-model-context" when !empty && Fields(parameters, [], ["content", "structuredContent"]) &&
                        OptionalObject(parameters, "structuredContent") && (!parameters.TryGetProperty("content", out var content) ||
                        (content.ValueKind == JsonValueKind.Array && content.EnumerateArray().All(v => v.ValueKind == JsonValueKind.Object))) => Verb.UpdateContext,
                    _ => null
                };
            }
            return verb is { } value ? new(value, id.Clone(), parameters.Clone()) : null;
        }
        catch (JsonException) { return null; }
    }

    private static bool Unique(JsonElement element) => element.ValueKind switch
    {
        JsonValueKind.Object => element.EnumerateObject().Select(p => p.Name).Distinct(StringComparer.Ordinal).Count() ==
            element.EnumerateObject().Count() && element.EnumerateObject().All(p => Unique(p.Value)),
        JsonValueKind.Array => element.EnumerateArray().All(Unique),
        _ => true
    };

    private static bool Fields(JsonElement value, string[] required, string[] optional) =>
        value.ValueKind == JsonValueKind.Object && required.All(name => value.TryGetProperty(name, out _)) &&
        value.EnumerateObject().All(prop => required.Contains(prop.Name) || optional.Contains(prop.Name));

    private static bool OptionalObject(JsonElement value, string key) =>
        !value.TryGetProperty(key, out var child) || child.ValueKind == JsonValueKind.Object;

    private static bool String(JsonElement value, string key, out string text)
    {
        text = "";
        if (value.ValueKind != JsonValueKind.Object || !value.TryGetProperty(key, out var child) ||
            child.ValueKind != JsonValueKind.String || child.GetString() is not { Length: > 0 and <= 4096 } stringValue) return false;
        text = stringValue;
        return true;
    }
}
