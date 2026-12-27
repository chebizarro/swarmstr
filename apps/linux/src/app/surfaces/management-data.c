#include "management.h"
#include "canvas.h"

static const struct { const char *feature, *method; } operations[] = {
    [MANAGEMENT_JOBS] = {METIQ_DESKTOP_FEATURE_routine_read, METIQ_DESKTOP_METHOD_cron_list},
    [MANAGEMENT_HISTORY] = {METIQ_DESKTOP_FEATURE_routine_read, METIQ_DESKTOP_METHOD_cron_runs},
    [MANAGEMENT_RUN] = {METIQ_DESKTOP_FEATURE_routine_run, METIQ_DESKTOP_METHOD_cron_run},
    [MANAGEMENT_ARTIFACTS] = {METIQ_DESKTOP_FEATURE_artifact_library, METIQ_DESKTOP_METHOD_artifacts_list},
    [MANAGEMENT_ARTIFACT] = {METIQ_DESKTOP_FEATURE_artifact_library, METIQ_DESKTOP_METHOD_artifacts_get},
    [MANAGEMENT_PREVIEW] = {METIQ_DESKTOP_FEATURE_artifact_library, METIQ_DESKTOP_METHOD_artifacts_download},
    [MANAGEMENT_HEALTH] = {METIQ_DESKTOP_FEATURE_daemon_health, METIQ_DESKTOP_METHOD_health},
    [MANAGEMENT_STATUS] = {METIQ_DESKTOP_FEATURE_daemon_health, METIQ_DESKTOP_METHOD_status},
    [MANAGEMENT_USAGE] = {METIQ_DESKTOP_FEATURE_usage, METIQ_DESKTOP_METHOD_usage_status},
    [MANAGEMENT_DOCTOR] = {METIQ_DESKTOP_FEATURE_doctor, METIQ_DESKTOP_METHOD_diagnostics_doctor},
};

const MetiqDesktopFeatureRule *management_feature(ManagementOperation op)
{
    return app_surface_feature(operations[op].feature);
}
const char *management_method(ManagementOperation op) { return operations[op].method; }

GBytes *management_artifact_bytes(const json_t *payload, const char *id)
{
    const gsize limit = 16 << 20; /* artifacts.Store.MaxBlobBytes */
    const json_t *metadata = json_object_get(payload, "artifact");
    const char *encoded = app_string(payload, "data");
    const json_t *size = json_object_get(metadata, "sizeBytes");
    if (!id || g_strcmp0(id, app_string(metadata, "id")) ||
        g_strcmp0("base64", app_string(payload, "encoding")) || !encoded ||
        strlen(encoded) > ((limit + 2) / 3) * 4 || !json_is_integer(size)) return NULL;
    gsize length = 0;
    g_autofree guchar *decoded = g_base64_decode(encoded, &length);
    if (length > limit || json_integer_value(size) != (json_int_t)length) return NULL;
    g_autofree char *canonical = g_base64_encode(decoded, length);
    if (strcmp(canonical, encoded)) return NULL;
    return g_bytes_new_take(g_steal_pointer(&decoded), length);
}

static void field(json_t *rows, const char *id, const char *text)
{
    json_array_append_new(rows, json_pack("{s:s,s:s}", "id", id, "text", text));
}

static gboolean count_field(json_t *rows, const json_t *object, const char *key, const char *label, const char *suffix)
{
    const json_t *value = json_object_get(object, key);
    if (!json_is_integer(value)) return FALSE;
    g_autofree char *text = g_strdup_printf("%" JSON_INTEGER_FORMAT "%s", json_integer_value(value), suffix);
    field(rows, label, text);
    return TRUE;
}

static const char *remediation(const char *id, const char *status)
{
    if (!strcmp(status, "pass")) return "";
    if (!strcmp(id, "bootstrap")) return " Ask the daemon operator to check the bootstrap file and its permissions.";
    if (!strcmp(id, "relays")) return " Configure the daemon’s read and write relays.";
    if (!strcmp(id, "memory")) return " Check whether a local memory index is configured.";
    if (!strcmp(id, "admin")) return " Check HTTP admin reachability from the daemon host.";
    return " Review this check with the daemon operator.";
}

json_t *management_project(ManagementOperation op, const json_t *payload, const char *id)
{
    g_autoptr(json_t) rows = json_array();
    const json_t *array = NULL;
    switch (op) {
    case MANAGEMENT_JOBS: array = json_object_get(payload, "jobs"); break;
    case MANAGEMENT_HISTORY: array = json_object_get(payload, "runs"); break;
    case MANAGEMENT_ARTIFACTS: array = json_object_get(payload, "artifacts"); break;
    case MANAGEMENT_DOCTOR: array = json_object_get(payload, "checks"); break;
    case MANAGEMENT_RUN:
        if (!json_is_true(json_object_get(payload, "ok")) ||
            g_strcmp0(id, app_string(json_object_get(payload, "run"), "job_id"))) return NULL;
        field(rows, "Routine", "Run recorded.");
        break;
    case MANAGEMENT_ARTIFACT:
    case MANAGEMENT_PREVIEW: {
        const json_t *artifact = json_object_get(payload, "artifact");
        const char *mime = app_string(artifact, "mimeType");
        if (!id || g_strcmp0(id, app_string(artifact, "id"))) return NULL;
        if (op == MANAGEMENT_PREVIEW) {
            const char *data = app_string(payload, "data");
            if ((g_strcmp0(mime, "text/plain") && !canvas_html_mime(mime)) || g_strcmp0(app_string(payload, "encoding"), "base64") ||
                !data || strlen(data) > 87384) return NULL;
            gsize length = 0;
            g_autofree guchar *bytes = g_base64_decode(data, &length);
            if (length > 65536 || !g_utf8_validate((char *)bytes, length, NULL)) return NULL;
            g_autofree char *preview = g_strndup((char *)bytes, length);
            field(rows, "Preview", preview);
        } else {
            const char *title = app_string(artifact, "title");
            field(rows, "Artifact", title ? title : id);
            if (mime) field(rows, "Type", mime);
            count_field(rows, artifact, "sizeBytes", "Size", " bytes");
        }
        break;
    }
    case MANAGEMENT_HEALTH: {
        const json_t *ok = json_object_get(payload, "ok");
        if (!json_is_boolean(ok)) return NULL;
        field(rows, "Health", json_is_true(ok) ? "Healthy" : "Unhealthy");
        break;
    }
    case MANAGEMENT_STATUS:
        if (!count_field(rows, payload, "uptime_seconds", "Daemon Uptime", " s")) return NULL;
        break;
    case MANAGEMENT_USAGE: {
        const json_t *totals = json_object_get(payload, "totals");
        if (!json_is_object(totals)) return NULL;
        count_field(rows, totals, "control_calls", "Control Calls", "");
        count_field(rows, totals, "chat_aborts", "Chat Aborts", "");
        count_field(rows, totals, "dm_inbound", "Messages Received", "");
        count_field(rows, totals, "dm_outbound", "Messages Sent", "");
        break;
    }
    default: return NULL;
    }
    if (op == MANAGEMENT_JOBS || op == MANAGEMENT_HISTORY || op == MANAGEMENT_ARTIFACTS || op == MANAGEMENT_DOCTOR) {
        if (!json_is_array(array)) return NULL;
        size_t i;
        json_t *item;
        g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
        json_array_foreach(array, i, item) {
            const char *key = app_string(item, op == MANAGEMENT_HISTORY ? "run_id" : "id");
            const char *text = app_string(item, op == MANAGEMENT_JOBS ? "schedule" :
                op == MANAGEMENT_HISTORY ? "status" : op == MANAGEMENT_ARTIFACTS ? "title" : "message");
            g_autofree char *detail = NULL;
            if (!key || !*key || !g_hash_table_add(seen, (gpointer)key)) return NULL;
            if (op == MANAGEMENT_ARTIFACTS && !text) text = key;
            if (!text) return NULL;
            if (op == MANAGEMENT_JOBS && json_is_false(json_object_get(item, "enabled")))
                detail = g_strconcat(text, " (disabled)", NULL);
            if (op == MANAGEMENT_DOCTOR) {
                const char *status = app_string(item, "status");
                if (!status) return NULL;
                detail = g_strdup_printf("%s: %s%s", status, text, remediation(key, status));
            }
            field(rows, key, detail ? detail : text);
        }
    }
    return g_steal_pointer(&rows);
}
