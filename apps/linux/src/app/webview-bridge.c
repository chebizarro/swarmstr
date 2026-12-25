#include "webview-bridge.h"

#include <string.h>

static int string_is(const json_t *value, const char *text)
{
    return json_is_string(value) && !strcmp(json_string_value(value), text);
}

static int text(const json_t *value)
{
    return json_is_string(value) && json_string_length(value) > 0 && json_string_length(value) <= 4096;
}

static int fields(const json_t *value, const char *const *required, const char *const *optional)
{
    if (!json_is_object(value)) return 0;
    size_t count = 0;
    for (; *required; required++, count++)
        if (!json_object_get(value, *required)) return 0;
    for (; *optional; optional++) count += json_object_get(value, *optional) != NULL;
    return count == json_object_size(value);
}

#define FIELDS(value, required, optional) fields(value, (const char *const[]) required, (const char *const[]) optional)
#define KEYS(...) { __VA_ARGS__, NULL }
#define NONE { NULL }

static int optional_object(const json_t *value, const char *key)
{
    const json_t *child = json_object_get(value, key);
    return !child || json_is_object(child);
}

const char *metiq_web_bridge_decode(const json_t *message, int board, MetiqWebVerb *verb)
{
    const char *method = json_string_value(json_object_get(message, "method"));
    const json_t *id = json_object_get(message, "id");
    const json_t *params = json_object_get(message, "params");
    if (!method || (params && !json_is_object(params))) return NULL;
    int empty = !params || json_object_size(params) == 0;
    if (board) {
        if (!FIELDS(message, KEYS("source", "type", "id", "method", "params"), NONE) ||
            !string_is(json_object_get(message, "source"), "metiq-board-widget") ||
            !string_is(json_object_get(message, "type"), "request") || !text(id) || json_string_length(id) > 128) return NULL;
        if (!strcmp(method, "prompt.authorize") && empty) *verb = METIQ_WEB_BOARD_AUTHORIZE;
        else if (!strcmp(method, "data.read") && FIELDS(params, KEYS("bindingId"), KEYS("params")) &&
                 text(json_object_get(params, "bindingId")) && optional_object(params, "params")) *verb = METIQ_WEB_BOARD_READ;
        else if (!strcmp(method, "action") && FIELDS(params, KEYS("action"), KEYS("jobId", "params")) &&
                 text(json_object_get(params, "action")) && optional_object(params, "params") &&
                 (!json_object_get(params, "jobId") || text(json_object_get(params, "jobId")))) *verb = METIQ_WEB_BOARD_ACTION;
        else if (!strcmp(method, "event") && FIELDS(params, KEYS("payload"), NONE)) *verb = METIQ_WEB_BOARD_EVENT;
        else return NULL;
        return "board-frame";
    }
    if (!FIELDS(message, KEYS("jsonrpc", "method"), KEYS("id", "params")) ||
        !string_is(json_object_get(message, "jsonrpc"), "2.0")) return NULL;
    if (!strcmp(method, "ui/notifications/initialized") && !id && empty) {
        *verb = METIQ_WEB_MCP_INITIALIZED;
        return "mcp-app-read";
    }
    if (!text(id) && (!json_is_integer(id) || json_integer_value(id) < -9007199254740991LL ||
        json_integer_value(id) > 9007199254740991LL)) return NULL;
    if (!strcmp(method, "ui/initialize") && FIELDS(params, KEYS("appInfo", "appCapabilities", "protocolVersion"), NONE)) {
        const json_t *info = json_object_get(params, "appInfo");
        if (!FIELDS(info, KEYS("name", "version"), NONE) || !text(json_object_get(info, "name")) ||
            !text(json_object_get(info, "version")) || !text(json_object_get(params, "protocolVersion")) ||
            !json_is_object(json_object_get(params, "appCapabilities"))) return NULL;
        *verb = METIQ_WEB_MCP_INITIALIZE;
    } else if ((empty || (FIELDS(params, KEYS("cursor"), NONE) && text(json_object_get(params, "cursor")))) &&
        (!strcmp(method, "tools/list") || !strcmp(method, "resources/list") || !strcmp(method, "resources/templates/list"))) {
        *verb = !strcmp(method, "tools/list") ? METIQ_WEB_MCP_LIST_TOOLS :
            !strcmp(method, "resources/list") ? METIQ_WEB_MCP_LIST_RESOURCES : METIQ_WEB_MCP_LIST_TEMPLATES;
    }
    else if (!strcmp(method, "resources/read") && FIELDS(params, KEYS("uri"), NONE) &&
        text(json_object_get(params, "uri"))) *verb = METIQ_WEB_MCP_READ_RESOURCE;
    else if (!strcmp(method, "tools/call") && FIELDS(params, KEYS("name"), KEYS("arguments")) &&
        text(json_object_get(params, "name")) && optional_object(params, "arguments")) {
        *verb = METIQ_WEB_MCP_CALL_TOOL;
        return "mcp-app-interactive";
    } else if (!strcmp(method, "ui/update-model-context") && !empty &&
        FIELDS(params, NONE, KEYS("content", "structuredContent")) && optional_object(params, "structuredContent")) {
        const json_t *content = json_object_get(params, "content");
        if (content && !json_is_array(content)) return NULL;
        for (size_t i = 0; i < json_array_size(content); i++)
            if (!json_is_object(json_array_get(content, i))) return NULL;
        *verb = METIQ_WEB_MCP_UPDATE_CONTEXT;
        return "mcp-app-interactive";
    } else return NULL;
    return "mcp-app-read";
}
