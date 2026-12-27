#define _POSIX_C_SOURCE 200809L
#include "helper-trust.h"
#include <archive.h>
#include <archive_entry.h>
#include <errno.h>
#include <fcntl.h>
#include <jansson.h>
#include <openssl/pem.h>
#include <sys/stat.h>
#include <unistd.h>

#define MAX_PAYLOAD (256 * 1024 * 1024)
#define MAX_MANIFEST (1024 * 1024)
G_DEFINE_AUTOPTR_CLEANUP_FUNC(json_t, json_decref)
G_DEFINE_AUTOPTR_CLEANUP_FUNC(BIO, BIO_free)
G_DEFINE_AUTOPTR_CLEANUP_FUNC(EVP_PKEY, EVP_PKEY_free)
G_DEFINE_AUTOPTR_CLEANUP_FUNC(EVP_MD_CTX, EVP_MD_CTX_free)
typedef struct archive Archive;
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Archive, archive_read_free)

static gboolean directories_owned(const char *path, uid_t owner)
{
    g_autofree char *canonical = g_canonicalize_filename(path, NULL);
    if (strcmp(path, canonical)) return FALSE;
    for (g_autofree char *dir = g_strdup(path); ; ) {
        struct stat st;
        if (lstat(dir, &st) || !S_ISDIR(st.st_mode) || (st.st_uid != 0 && st.st_uid != owner) ||
            (st.st_mode & (S_IWGRP | S_IWOTH))) return FALSE;
        if (!strcmp(dir, "/")) return TRUE;
        char *parent = g_path_get_dirname(dir);
        g_free(dir);
        dir = parent;
    }
}

/* Open nonblocking before inspecting type; a swapped FIFO must not block the
 * trust check. Hash/read the opened file, never a second lookup of its path. */
static GBytes *read_owned(const char *path, uid_t owner, gboolean executable, gsize max)
{
    g_autofree char *parent = g_path_get_dirname(path);
    if (!directories_owned(parent, owner)) return NULL;
    int fd = open(path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK);
    if (fd < 0) return NULL;
    struct stat st;
    GBytes *bytes = NULL;
    if (!fstat(fd, &st) && S_ISREG(st.st_mode) && st.st_uid == owner &&
        !(st.st_mode & (S_IWGRP | S_IWOTH | S_ISUID | S_ISGID)) &&
        (!executable || ((st.st_mode & S_IXUSR) && !access(path, X_OK))) &&
        st.st_size > 0 && (guint64)st.st_size <= max) {
        g_autofree guint8 *data = g_malloc(st.st_size);
        gsize size = 0;
        while (size < (gsize)st.st_size) {
            ssize_t n = read(fd, data + size, st.st_size - size);
            if (n < 0 && errno == EINTR) continue;
            if (n <= 0) break;
            size += n;
        }
        guint8 extra;
        if (size == (gsize)st.st_size && read(fd, &extra, 1) == 0)
            bytes = g_bytes_new_take(g_steal_pointer(&data), size);
    }
    close(fd);
    return bytes;
}

static gboolean digest_matches(GBytes *bytes, const char *expected)
{
    if (!bytes || !expected) return FALSE;
    g_autofree char *actual = g_compute_checksum_for_bytes(G_CHECKSUM_SHA256, bytes);
    return !strcmp(actual, expected);
}

static gboolean executable_matches(const char *dir, const char *name, uid_t owner, const char *digest)
{
    g_autofree char *path = g_build_filename(dir, name, NULL);
    g_autoptr(GBytes) binary = read_owned(path, owner, TRUE, MAX_PAYLOAD);
    return digest_matches(binary, digest);
}

static gboolean authenticated(const char *identity, GBytes *manifest, GBytes *signature)
{
    if (!identity || !manifest || !signature) return FALSE;
    g_autoptr(json_t) parsed = json_loads(identity, JSON_REJECT_DUPLICATES, NULL);
    json_t *keys = json_object_get(parsed, "rsa_public_keys"), *entry;
    size_t index, size, sig_size;
    const void *data = g_bytes_get_data(manifest, &size), *sig = g_bytes_get_data(signature, &sig_size);
    json_array_foreach(keys, index, entry) {
        const char *pem = json_string_value(entry);
        if (!pem) continue;
        g_autoptr(BIO) bio = BIO_new_mem_buf(pem, -1);
        g_autoptr(EVP_PKEY) key = bio ? PEM_read_bio_PUBKEY(bio, NULL, NULL, NULL) : NULL;
        g_autoptr(EVP_MD_CTX) ctx = EVP_MD_CTX_new();
        if (ctx && key && EVP_PKEY_base_id(key) == EVP_PKEY_RSA && EVP_PKEY_bits(key) >= 2048 &&
            EVP_DigestVerifyInit(ctx, NULL, EVP_sha256(), NULL, key) == 1 &&
            EVP_DigestVerify(ctx, sig, sig_size, data, size) == 1) return TRUE;
    }
    return FALSE;
}

static GBytes *verified_archive(const char *dir, uid_t owner, const char *identity)
{
#if defined(__aarch64__)
    const char *arch = "arm64";
#elif defined(__x86_64__)
    const char *arch = "amd64";
#else
    const char *arch = NULL;
#endif
    if (!arch) return NULL;
    g_autofree char *mp = g_build_filename(dir, "manifest.json", NULL);
    g_autofree char *sp = g_build_filename(dir, "manifest.json.sig", NULL);
    g_autoptr(GBytes) manifest = read_owned(mp, owner, FALSE, MAX_MANIFEST);
    g_autoptr(GBytes) signature = read_owned(sp, owner, FALSE, MAX_MANIFEST);
    if (!authenticated(identity, manifest, signature)) return NULL;
    gsize size;
    const char *raw = g_bytes_get_data(manifest, &size);
    g_autoptr(json_t) doc = json_loadb(raw, size, JSON_REJECT_DUPLICATES, NULL);
    const char *tag = json_string_value(json_object_get(doc, "tag"));
    if (json_integer_value(json_object_get(doc, "schema_version")) != 1 || !tag || strlen(tag) > 200 ||
        !g_regex_match_simple("\\Av(0|[1-9][0-9]{0,3})\\.(0|[1-9][0-9]?)\\.(0|[1-9][0-9]?)(-(alpha|beta|rc)\\.(0|[1-9][0-9]*))?\\z", tag, 0, 0))
        return NULL;
    g_autofree char *asset = g_strdup_printf("metiq-%s-linux-%s.tar.gz", tag, arch);
    json_t *match = NULL, *entry;
    size_t index;
    json_array_foreach(json_object_get(doc, "artifacts"), index, entry) {
        if (g_strcmp0(json_string_value(json_object_get(entry, "name")), asset)) continue;
        if (match || g_strcmp0(json_string_value(json_object_get(entry, "os")), "linux") ||
            g_strcmp0(json_string_value(json_object_get(entry, "arch")), arch) ||
            g_strcmp0(json_string_value(json_object_get(entry, "component")), "cli-daemon")) return NULL;
        match = entry;
    }
    json_int_t length = json_integer_value(json_object_get(match, "size"));
    if (length <= 0 || length > MAX_PAYLOAD) return NULL;
    g_autofree char *path = g_build_filename(dir, asset, NULL);
    g_autoptr(GBytes) archive = read_owned(path, owner, FALSE, length);
    if (!archive || g_bytes_get_size(archive) != (gsize)length ||
        !digest_matches(archive, json_string_value(json_object_get(match, "sha256")))) return NULL;
    return g_steal_pointer(&archive);
}

/* Read the same bytes that passed the manifest's digest check. No extraction
 * or shell; only the two regular members of the paired release asset. */
static gboolean generation_matches(const char *dir, uid_t owner, gboolean paired, const char *identity)
{
    g_autoptr(GBytes) bytes = verified_archive(dir, owner, identity);
    g_autoptr(Archive) archive = archive_read_new();
    if (!bytes || !archive) return FALSE;
    archive_read_support_filter_gzip(archive);
    archive_read_support_format_tar(archive);
    gsize size;
    const void *data = g_bytes_get_data(bytes, &size);
    if (archive_read_open_memory(archive, data, size) != ARCHIVE_OK) return FALSE;
    struct archive_entry *entry;
    guint seen = 0;
    int status;
    while ((status = archive_read_next_header(archive, &entry)) == ARCHIVE_OK) {
        const char *name = archive_entry_pathname(entry);
        guint bit = !g_strcmp0(name, "metiq") ? 1 : !g_strcmp0(name, "metiqd") ? 2 : 0;
        if (!bit || (seen & bit) || archive_entry_filetype(entry) != AE_IFREG || archive_entry_hardlink(entry) ||
            archive_entry_size(entry) <= 0 || archive_entry_size(entry) > MAX_PAYLOAD) return FALSE;
        seen |= bit;
        if (bit == 2 && !paired) {
            if (archive_read_data_skip(archive) != ARCHIVE_OK) return FALSE;
            continue;
        }
        g_autoptr(GChecksum) digest = g_checksum_new(G_CHECKSUM_SHA256);
        guint8 buf[65536];
        la_ssize_t n;
        while ((n = archive_read_data(archive, buf, sizeof buf)) > 0) g_checksum_update(digest, buf, n);
        if (n < 0 || !executable_matches(dir, name, owner, g_checksum_get_string(digest))) return FALSE;
    }
    return status == ARCHIVE_EOF && seen == 3;
}

static char *owned_link(const char *path, uid_t owner)
{
    struct stat st;
    return !lstat(path, &st) && S_ISLNK(st.st_mode) && st.st_uid == owner ? g_file_read_link(path, NULL) : NULL;
}

char *metiq_helper_verify(const char *launcher, uid_t owner, gboolean paired,
                          const char *cli_pin, const char *daemon_pin, const char *release_identity)
{
    g_autofree char *basename = g_path_get_basename(launcher);
    g_autofree char *bin = g_path_get_dirname(launcher);
    if (strcmp(basename, "metiq") || !g_path_is_absolute(launcher)) return NULL;
    if (cli_pin && *cli_pin) {
        if (!executable_matches(bin, "metiq", owner, cli_pin) ||
            (paired && !executable_matches(bin, "metiqd", owner, daemon_pin))) return NULL;
        return g_strdup(launcher);
    }
    if (!directories_owned(bin, owner)) return NULL;
    g_autofree char *cli_link = owned_link(launcher, owner);
    if (g_strcmp0(cli_link, "../.metiq-install/active/metiq")) return NULL;
    if (paired) {
        g_autofree char *daemon = g_build_filename(bin, "metiqd", NULL);
        g_autofree char *link = owned_link(daemon, owner);
        if (g_strcmp0(link, "../.metiq-install/active/metiqd")) return NULL;
    }
    g_autofree char *root = g_build_filename(bin, "..", ".metiq-install", NULL);
    g_autofree char *canonical = g_canonicalize_filename(root, NULL);
    if (!directories_owned(canonical, owner)) return NULL;
    g_autofree char *pointer = g_build_filename(canonical, "active", NULL);
    g_autofree char *gen = owned_link(pointer, owner);
    if (!gen || !g_regex_match_simple("\\Agen-[0-9]+\\z", gen, 0, 0)) return NULL;
    g_autofree char *dir = g_build_filename(canonical, gen, NULL);
    if (!generation_matches(dir, owner, paired, release_identity)) return NULL;
    return g_build_filename(dir, "metiq", NULL);
}
