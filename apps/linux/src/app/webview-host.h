#pragma once

#include <gtk/gtk.h>
#include "webview-bridge.h"

#define METIQ_TYPE_WEB_COMPONENT_HOST (metiq_web_component_host_get_type())
G_DECLARE_FINAL_TYPE(MetiqWebComponentHost, metiq_web_component_host, METIQ, WEB_COMPONENT_HOST, GtkBox)

gboolean metiq_web_component_engine_available(void);

/* Returns a widget owned by its native parent (or NULL without the engine).
 * Accepts only document bytes: no gateway URL, credentials, or bridge. */
GtkWidget *metiq_web_component_new_static(const char *html);

/* Exactly one of mcp_html and ticketed_board_uri is non-NULL. ready receives
 * the unparented widget (or NULL), after the deny-by-default filter is ready.
 * dispatch_data is owned by the view or released if creation fails. */
typedef void (*MetiqWebReady)(GtkWidget *widget, void *data);
/* Async dispatch borrows the request and must invoke finish exactly once.
 * finish takes ownership of the reply. The MCP path never grants origins. */
typedef void (*MetiqWebFinish)(json_t *reply, void *data);
typedef void (*MetiqWebDispatchAsync)(MetiqWebVerb, const json_t *, const json_t *, void *, MetiqWebFinish, void *);
void metiq_web_component_new_mcp(const char *html, MetiqWebAuthorize, MetiqWebDispatchAsync,
    void *data, GDestroyNotify, MetiqWebReady, void *ready_data);
void metiq_web_component_new_board(const char *uri, const char *const *origins,
    MetiqWebAuthorize, MetiqWebDispatchAsync, void *, GDestroyNotify, MetiqWebReady, void *);
void metiq_web_component_new_scripted(const char *mcp_html, const char *ticketed_board_uri,
    const char *const *granted_origins, MetiqWebAuthorize authorize, MetiqWebDispatch dispatch,
    void *dispatch_data, GDestroyNotify release, MetiqWebReady ready, void *ready_data);
