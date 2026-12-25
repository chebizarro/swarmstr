#ifdef __APPLE__
#define _DARWIN_C_SOURCE
#else
#define _POSIX_C_SOURCE 200809L
#endif
#include "trust.h"

#include <errno.h>
#include <fcntl.h>
#include <sodium.h>
#include <sys/stat.h>
#include <unistd.h>

const char *app_string(const json_t *object, const char *key)
{
    const json_t *value = json_object_get(object, key);
    const char *s = json_string_value(value);
    return s && strlen(s) == json_string_length(value) ? s : NULL;
}

gboolean app_contains(const json_t *array, const char *string)
{
    size_t i;
    json_t *v;
    json_array_foreach(array, i, v)
        if (!g_strcmp0(json_string_value(v), string)) return TRUE;
    return FALSE;
}

json_t *app_local_profile(const char *endpoint)
{
    return app_gateway_profile(APP_TRANSPORT_LOCAL, endpoint);
}

AppTransport app_transport(const json_t *profile)
{
    const char *transport = app_string(profile, "transport");
    if (!g_strcmp0(transport, "local")) return APP_TRANSPORT_LOCAL;
    if (!g_strcmp0(transport, "wss")) return APP_TRANSPORT_WSS;
    return APP_TRANSPORT_UNSUPPORTED;
}

gboolean app_reject_unqualified_fips(const json_t *profile, GError **error)
{
    if (g_strcmp0(app_string(profile, "transport"), "fips")) return FALSE;

    const char *endpoint = app_string(profile, "endpoint");
    g_autoptr(GUri) uri = endpoint ? g_uri_parse(endpoint, G_URI_FLAGS_NONE, NULL) : NULL;
    g_autoptr(GInetAddress) expected = metiq_fips_address(app_string(profile, "peer_pubkey"), NULL);
    const char *host = uri ? g_uri_get_host(uri) : NULL;
    g_autoptr(GInetAddress) actual = host ? g_inet_address_new_from_string(host) : NULL;
    if (!metiq_profile_validate(profile, NULL) || !expected || !actual ||
        !g_inet_address_equal(expected, actual) || g_uri_get_port(uri) == 0 || g_uri_get_port(uri) > 65535) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_TRUST, "Invalid FIPS profile or peer address mismatch");
    } else {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED, APP_FIPS_UNAVAILABLE);
    }
    return TRUE;
}

json_t *app_gateway_profile(AppTransport transport, const char *endpoint)
{
    g_autofree char *id = g_uuid_string_random(), *ref = g_uuid_string_random();
    g_autoptr(GUri) uri = g_uri_parse(endpoint, G_URI_FLAGS_NONE, NULL);
    if (transport == APP_TRANSPORT_UNSUPPORTED || !uri || g_uri_get_port(uri) == 0 || g_uri_get_port(uri) > 65535)
        return NULL;
    gboolean remote = transport == APP_TRANSPORT_WSS;
    g_autoptr(json_t) row = json_pack("{s:i,s:s,s:s,s:s,s:s}", "schema_version", remote ? 2 : 1, "id", id,
                     "credential_ref", ref, "transport", remote ? "wss" : "local", "endpoint", endpoint);
    return metiq_profile_validate(row, NULL) ? g_steal_pointer(&row) : NULL;
}

json_t *app_pairing_auth(const json_t *profile, const char *path, const char *code, GError **error)
{
    if (app_reject_unqualified_fips(profile, error)) return NULL;
    switch (app_transport(profile)) {
    case APP_TRANSPORT_LOCAL:
        if (!code || !*code) return app_local_bootstrap(path, error);
        break;
    case APP_TRANSPORT_WSS:
        if (!code || !*code) {
            g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_UNPAIRED, "Enter a setup code from an authorized operator");
            return NULL;
        }
        break;
    default:
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_UNSUPPORTED, "Gateway transport unavailable");
        return NULL;
    }
    return json_pack("{s:s}", "bootstrapToken", code);
}

char *app_profile_slot(const json_t *profile)
{
    return g_strdup_printf("%s/%s/operator", app_string(profile, "id"),
                           app_string(profile, "credential_ref"));
}

void app_wipe_entry_copy(char *text)
{
    if (text) sodium_memzero(text, strlen(text));
}

/* Walk from / so symlinks in parent components cannot redirect credential reads.
 * O_NONBLOCK prevents opening an operator-supplied FIFO from hanging the UI. */
static int open_bootstrap(const char *path)
{
    if (!path || !g_path_is_absolute(path)) return -1;
    g_auto(GStrv) parts = g_strsplit(path + 1, "/", -1);
    int dir = open("/", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    for (guint i = 0; dir >= 0 && parts[i]; i++) {
        int next = -1;
        if (*parts[i] && strcmp(parts[i], ".") && strcmp(parts[i], ".."))
            next = openat(dir, parts[i], O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK |
                          (parts[i + 1] ? O_DIRECTORY : 0));
        close(dir);
        dir = next;
    }
    return dir;
}

json_t *app_local_bootstrap(const char *path, GError **error)
{
    const gsize limit = 64 * 1024;
    g_autofree char *bytes = g_malloc(limit + 1);
    int fd = open_bootstrap(path);
    struct stat st;
    gsize used = 0;
    g_autoptr(json_t) doc = NULL;
    if (fd >= 0 && fstat(fd, &st) == 0 && S_ISREG(st.st_mode) &&
        st.st_uid == getuid() && (st.st_mode & 07777) == 0600) {
        while (used <= limit) {
            ssize_t n = read(fd, bytes + used, limit + 1 - used);
            if (n == 0) {
                if (used <= limit) doc = json_loadb(bytes, used, JSON_REJECT_DUPLICATES, NULL);
                break;
            }
            if (n < 0 && errno == EINTR) continue;
            if (n < 0) break;
            used += (gsize)n;
        }
    }
    if (fd >= 0) close(fd);
    sodium_memzero(bytes, used);
    const char *token = app_string(doc, "gateway_ws_token");
    if (token && *token && strlen(token) <= 4096)
        return json_pack("{s:s}", "token", token);
    g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_TRUST,
                        "Cannot read a shared token from the selected private bootstrap file");
    return NULL;
}
