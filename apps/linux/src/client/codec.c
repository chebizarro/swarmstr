#include "private.h"
#include <sodium.h>
#include <stdlib.h>
#include <string.h>

G_DEFINE_QUARK(metiq-error-quark, metiq_error)

static const unsigned char contract[] = {
#include "gateway-schema.inc"
};

gboolean go_space(gunichar c)
{
    return (c >= 9 && c <= 13) || c == 32 || c == 0x85 || c == 0xa0 || c == 0x1680 ||
           (c >= 0x2000 && c <= 0x200a) || c == 0x2028 || c == 0x2029 ||
           c == 0x202f || c == 0x205f || c == 0x3000;
}

gboolean has_string(const json_t *array, const char *value)
{
    size_t i;
    json_t *item;
    json_array_foreach(array, i, item)
        if (!g_strcmp0(json_string_value(item), value))
            return TRUE;
    return FALSE;
}

static gboolean matches_type(const json_t *type, const json_t *v)
{
    if (json_is_array(type)) {
        size_t i;
        json_t *item;
        json_array_foreach(type, i, item)
            if (matches_type(item, v))
                return TRUE;
        return FALSE;
    }
    const char *t = json_string_value(type);
    return (!g_strcmp0(t, "object") && json_is_object(v)) ||
           (!g_strcmp0(t, "array") && json_is_array(v)) ||
           (!g_strcmp0(t, "integer") && json_is_integer(v)) ||
           (!g_strcmp0(t, "number") && json_is_number(v)) ||
           (!g_strcmp0(t, "string") && json_is_string(v)) ||
           (!g_strcmp0(t, "boolean") && json_is_boolean(v)) ||
           (!g_strcmp0(t, "null") && json_is_null(v));
}

static gboolean matches_pattern(const char *pattern, const char *value)
{
    if (!pattern) return FALSE;
    if (!value) return TRUE;
    if (!strcmp(pattern, "\\S")) {
        while (*value && go_space(g_utf8_get_char(value))) value = g_utf8_next_char(value);
        return *value != 0;
    }
    if (!strcmp(pattern, "^\\S(?:[^\\r\\n\342\200\250\342\200\251]*\\S)?$")) {
        if (!*value || go_space(g_utf8_get_char(value))) return FALSE;
        gunichar last = 0;
        for (const char *p = value; *p; p = g_utf8_next_char(p)) {
            last = g_utf8_get_char(p);
            if (last == '\r' || last == '\n' || last == 0x2028 || last == 0x2029)
                return FALSE;
        }
        return !go_space(last);
    }
    /* Only fixed, compatible patterns from the checked-in memory and v4
     * contract. Do not interpret an arbitrary regular expression. */
    static const char *known[] = {
        "^[0-9a-f]{64}$", "^[0-9]{6}$", "^wss://[^/#?]+", "^bunker://",
        "^nostrpair://", "^nostrconnect://", "^https?://",
    };
    for (guint i = 0; i < G_N_ELEMENTS(known); i++)
        if (!strcmp(pattern, known[i]))
            return g_regex_match_simple(pattern, value, G_REGEX_DOLLAR_ENDONLY, 0);
    return FALSE;
}

/* Interpreter for the keywords in this one checked-in contract, not a general
 * JSON Schema API. Reject unknown keywords so contract additions fail closed. */
static gboolean match(const json_t *defs, const json_t *s, const json_t *v, guint depth)
{
    if (depth > 64 || !v)
        return FALSE;
    if (json_is_boolean(s))
        return json_is_true(s);
    if (!json_is_object(s))
        return FALSE;
    const char *k;
    json_t *rule;
    json_object_foreach((json_t *)s, k, rule) {
        if (!strcmp(k, "type")) {
            if (!matches_type(rule, v)) return FALSE;
        } else if (!strcmp(k, "$ref")) {
            const char *ref = json_string_value(rule);
            if (!ref || !g_str_has_prefix(ref, "#/$defs/") ||
                !match(defs, get(defs, ref + 8), v, depth + 1)) return FALSE;
        } else if (!strcmp(k, "const")) {
            if (!json_equal(rule, v)) return FALSE;
        } else if (!strcmp(k, "required") || !strcmp(k, "enum") ||
                   !strcmp(k, "allOf") || !strcmp(k, "anyOf") || !strcmp(k, "oneOf")) {
            size_t i, count = 0;
            json_t *item;
            json_array_foreach(rule, i, item) {
                if (!strcmp(k, "required"))
                    count += !json_is_object(v) || get(v, json_string_value(item)) != NULL;
                else if (!strcmp(k, "enum"))
                    count += json_equal(item, v);
                else
                    count += match(defs, item, v, depth + 1);
            }
            if (!strcmp(k, "required") || !strcmp(k, "allOf")) {
                if (count != json_array_size(rule)) return FALSE;
            } else if (!count || (!strcmp(k, "oneOf") && count != 1)) {
                return FALSE;
            }
        } else if (!strcmp(k, "properties") || !strcmp(k, "additionalProperties")) {
            const char *name;
            json_t *item;
            json_object_foreach((json_t *)v, name, item) {
                const json_t *prop = get(get(s, "properties"), name);
                if (!strcmp(k, "additionalProperties"))
                    prop = prop ? NULL : rule;
                if (prop && !match(defs, prop, item, depth + 1)) return FALSE;
            }
        } else if (!strcmp(k, "items")) {
            size_t i;
            json_t *item;
            json_array_foreach(v, i, item)
                if (!match(defs, rule, item, depth + 1)) return FALSE;
        } else if (!strcmp(k, "uniqueItems")) {
            /* The only uniqueItems array is string scopes. */
            g_autoptr(GHashTable) seen = g_hash_table_new(g_str_hash, g_str_equal);
            size_t i;
            json_t *item;
            json_array_foreach(v, i, item) {
                const char *value = json_string_value(item);
                if (!value || !g_hash_table_add(seen, (gpointer)value)) return FALSE;
            }
        } else if (!strcmp(k, "minProperties")) {
            if (!json_is_integer(rule) || json_integer_value(rule) < 0 ||
                (json_is_object(v) && json_object_size(v) < (guint64)json_integer_value(rule)))
                return FALSE;
        } else if (!strcmp(k, "minItems") || !strcmp(k, "maxItems")) {
            size_t n = json_array_size(v), bound = (size_t)json_integer_value(rule);
            if (json_is_array(v) && ((!strcmp(k, "minItems") && n < bound) ||
                                    (!strcmp(k, "maxItems") && n > bound))) return FALSE;
        } else if (!strcmp(k, "minimum") || !strcmp(k, "maximum")) {
            if (json_is_number(v)) {
                double n = json_number_value(v), bound = json_number_value(rule);
                if ((!strcmp(k, "minimum") && n < bound) ||
                    (!strcmp(k, "maximum") && n > bound)) return FALSE;
            }
        } else if (!strcmp(k, "minLength") || !strcmp(k, "maxLength")) {
            if (json_is_string(v)) {
                glong n = g_utf8_strlen(json_string_value(v), -1);
                json_int_t bound = json_integer_value(rule);
                if ((!strcmp(k, "minLength") && n < bound) || (!strcmp(k, "maxLength") && n > bound))
                    return FALSE;
            }
        } else if (!strcmp(k, "pattern")) {
            if (!matches_pattern(json_string_value(rule), json_string_value(v))) return FALSE;
        } else if (!strcmp(k, "format")) {
            if (g_strcmp0(json_string_value(rule), "date-time")) return FALSE;
            if (json_is_string(v)) {
                g_autoptr(GDateTime) parsed = g_date_time_new_from_iso8601(json_string_value(v), NULL);
                if (!parsed) return FALSE;
            }
        } else if (!strcmp(k, "if")) {
            const char *chosen = match(defs, rule, v, depth + 1) ? "then" : "else";
            const json_t *branch = get(s, chosen);
            if (branch && !match(defs, branch, v, depth + 1)) return FALSE;
        } else if (!strcmp(k, "not")) {
            if (match(defs, rule, v, depth + 1)) return FALSE;
        } else if (!strcmp(k, "description")) {
            /* A schema annotation does not constrain the payload. */
        } else if (strcmp(k, "then") && strcmp(k, "else")) {
            return FALSE;
        }
    }
    return TRUE;
}

gboolean valid(const char *definition, const json_t *value)
{
    static gsize once;
    if (g_once_init_enter(&once)) {
        json_t *root = json_loads((const char *)contract, JSON_REJECT_DUPLICATES, NULL);
        g_assert(root);
        g_once_init_leave(&once, (gsize)root);
    }
    const json_t *defs = get((const json_t *)once, "$defs");
    return match(defs, get(defs, definition), value, 0);
}

json_t *decode_frame(const void *data, gsize size, GError **error)
{
    if (size <= FRAME_MAX) {
        g_autoptr(json_t) frame = json_loadb(data, size, JSON_REJECT_DUPLICATES, NULL);
        const char *type = str(frame, "type");
        const char *def = !g_strcmp0(type, "event") ? "Event" :
                          !g_strcmp0(type, "res") ? "Response" : NULL;
        if (def && valid(def, frame) &&
            !(strcmp(type, "res") == 0 && json_is_true(get(frame, "ok")) &&
              json_is_object(get(frame, "error"))))
            return g_steal_pointer(&frame);
    }
    g_set_error_literal(error, METIQ_ERROR, size > FRAME_MAX ? METIQ_ERROR_LIMIT : METIQ_ERROR_PROTOCOL,
                        size > FRAME_MAX ? "read-limit" : "invalid gateway frame");
    return NULL;
}

gchar *encode_request(const char *id, const char *method, const json_t *params, GError **error)
{
    g_autoptr(json_t) frame = json_pack("{s:s,s:s,s:s}", "type", "req", "id", id, "method", method);
    if (frame && params) json_object_set(frame, "params", (json_t *)params);
    if (valid("Request", frame)) {
        char *encoded = json_dumps(frame, JSON_COMPACT);
        gchar *result = g_strdup(encoded);
        if (!strcmp(method, "connect") && encoded) sodium_memzero(encoded, strlen(encoded));
        free(encoded);
        if (result) return result;
    }
    g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_PROTOCOL, "invalid gateway request");
    return NULL;
}
