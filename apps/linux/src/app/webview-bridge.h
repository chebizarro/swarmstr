#pragma once

#include <jansson.h>

typedef enum {
    METIQ_WEB_BOARD_AUTHORIZE, METIQ_WEB_BOARD_READ, METIQ_WEB_BOARD_ACTION, METIQ_WEB_BOARD_EVENT,
    METIQ_WEB_MCP_INITIALIZE, METIQ_WEB_MCP_INITIALIZED, METIQ_WEB_MCP_LIST_TOOLS, METIQ_WEB_MCP_CALL_TOOL,
    METIQ_WEB_MCP_LIST_RESOURCES, METIQ_WEB_MCP_LIST_TEMPLATES, METIQ_WEB_MCP_READ_RESOURCE, METIQ_WEB_MCP_UPDATE_CONTEXT
} MetiqWebVerb;

/* request borrows the validated tree. id and params are absent only where
 * the protocol permits it. Return a new JSON reply, or NULL for no reply. */
typedef json_t *(*MetiqWebDispatch)(MetiqWebVerb verb, const json_t *id, const json_t *params, void *data);
typedef int (*MetiqWebAuthorize)(const char *feature, void *data);
const char *metiq_web_bridge_decode(const json_t *message, int board, MetiqWebVerb *verb);
