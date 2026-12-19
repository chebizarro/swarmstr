#include "private.h"
#include <sodium.h>
#include <stdint.h>
#include <string.h>

static gchar *trim(const char *s)
{
    if (!s) return g_strdup("");
    while (*s && go_space(g_utf8_get_char(s))) s = g_utf8_next_char(s);
    const char *end = s;
    for (const char *p = s; *p; p = g_utf8_next_char(p))
        if (!go_space(g_utf8_get_char(p))) end = g_utf8_next_char(p);
    return g_strndup(s, end - s);
}

gchar *device_preimage(const json_t *connect)
{
    const json_t *device = get(connect, "device"), *client = get(connect, "client");
    g_autofree gchar *id = trim(str(device, "id"));
    g_autofree gchar *client_id = trim(str(client, "id"));
    g_autofree gchar *mode = trim(str(client, "mode"));
    g_autofree gchar *nonce = trim(str(device, "nonce"));
    g_autofree gchar *platform = trim(str(client, "platform"));
    g_autofree gchar *family = trim(str(client, "deviceFamily"));
    for (gchar *p = platform; *p; p++) *p = g_ascii_tolower(*p);
    for (gchar *p = family; *p; p++) *p = g_ascii_tolower(*p);
    const char *role = str(connect, "role");
    g_autoptr(GString) scopes = g_string_new(NULL);
    size_t i;
    json_t *scope;
    json_array_foreach(get(connect, "scopes"), i, scope) {
        if (i) g_string_append_c(scopes, ',');
        g_string_append(scopes, json_string_value(scope));
    }
    const json_t *auth = get(connect, "auth");
    const char *credential = str(auth, "bootstrapToken");
    gchar *selected = NULL;
    if (!credential) {
        const char *fields[] = {"token", "deviceToken", "password"};
        for (i = 0; i < G_N_ELEMENTS(fields); i++) {
            selected = trim(str(auth, fields[i]));
            if (*selected) break;
            wipe_free(g_steal_pointer(&selected));
        }
        credential = selected ? selected : "";
    }
    gchar *result = g_strdup_printf("v3|%s|%s|%s|%s|%s|%" JSON_INTEGER_FORMAT "|%s|%s|%s|%s",
        id, client_id, mode, role && *role ? role : "operator", scopes->str,
        json_integer_value(get(device, "signedAt")), credential, nonce, platform, family);
    wipe_free(selected);
    return result;
}

gboolean sign_device(json_t *connect, const unsigned char seed[32])
{
    if (sodium_init() < 0) return FALSE;
    unsigned char pk[crypto_sign_PUBLICKEYBYTES], sk[crypto_sign_SECRETKEYBYTES];
    unsigned char hash[crypto_hash_sha256_BYTES], sig[crypto_sign_BYTES];
    char id[2 * sizeof hash + 1];
    char public_key[sodium_base64_ENCODED_LEN(sizeof pk, sodium_base64_VARIANT_URLSAFE_NO_PADDING)];
    char signature[sodium_base64_ENCODED_LEN(sizeof sig, sodium_base64_VARIANT_URLSAFE_NO_PADDING)];
    if (crypto_sign_seed_keypair(pk, sk, seed) != 0) {
        sodium_memzero(sk, sizeof sk);
        return FALSE;
    }
    crypto_hash_sha256(hash, pk, sizeof pk);
    json_t *device = get(connect, "device");
    json_object_set_new(device, "id", json_string(sodium_bin2hex(id, sizeof id, hash, sizeof hash)));
    json_object_set_new(device, "publicKey",
        json_string(sodium_bin2base64(public_key, sizeof public_key, pk, sizeof pk,
                                      sodium_base64_VARIANT_URLSAFE_NO_PADDING)));
    gchar *preimage = device_preimage(connect);
    int result = crypto_sign_detached(sig, NULL, (unsigned char *)preimage, strlen(preimage), sk);
    sodium_memzero(sk, sizeof sk);
    wipe_free(preimage);
    if (result != 0) return FALSE;
    return json_object_set_new(device, "signature",
        json_string(sodium_bin2base64(signature, sizeof signature, sig, sizeof sig,
                                      sodium_base64_VARIANT_URLSAFE_NO_PADDING))) == 0;
}

/* NIP-19's fixed-length public npub encoding. Only Bech32, not Bech32m or TLV. */
static uint32_t checksum_step(uint32_t sum, unsigned value)
{
    static const uint32_t generators[] = {0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3};
    unsigned high = sum >> 25;
    sum = ((sum & 0x1ffffff) << 5) ^ value;
    for (unsigned i = 0; i < G_N_ELEMENTS(generators); i++)
        if ((high >> i) & 1) sum ^= generators[i];
    return sum;
}

gboolean decode_npub(const char *npub, unsigned char key[32])
{
    const char alphabet[] = "qpzry9x8gf2tvdw0s3jn54khce6mua7l";
    if (!npub || strlen(npub) != 63) return FALSE;
    g_autofree gchar *lower = g_ascii_strdown(npub, -1);
    g_autofree gchar *upper = g_ascii_strup(npub, -1);
    if ((strcmp(lower, npub) && strcmp(upper, npub)) || !g_str_has_prefix(lower, "npub1"))
        return FALSE;
    uint32_t sum = 1, accum = 0;
    for (unsigned i = 0; i < 4; i++) sum = checksum_step(sum, lower[i] >> 5);
    sum = checksum_step(sum, 0);
    for (unsigned i = 0; i < 4; i++) sum = checksum_step(sum, lower[i] & 31);
    unsigned bits = 0, n = 0;
    for (unsigned i = 5; i < 63; i++) {
        const char *digit = strchr(alphabet, lower[i]);
        if (!digit) return FALSE;
        unsigned value = digit - alphabet;
        sum = checksum_step(sum, value);
        if (i >= 57) continue; /* checksum, not key data */
        accum = (accum << 5) | value;
        bits += 5;
        if (bits >= 8) {
            bits -= 8;
            key[n++] = (unsigned char)(accum >> bits);
        }
    }
    return sum == 1 && n == 32 && !(accum & ((1u << bits) - 1));
}

GInetAddress *metiq_fips_address(const gchar *npub, GError **error)
{
    unsigned char key[32], hash[crypto_hash_sha256_BYTES], address[16];
    if (!decode_npub(npub, key) || sodium_init() < 0) {
        g_set_error_literal(error, METIQ_ERROR, METIQ_ERROR_TRUST, "invalid FIPS peer npub");
        return NULL;
    }
    crypto_hash_sha256(hash, key, sizeof key);
    address[0] = 0xfd;
    memcpy(address + 1, hash, 15);
    return g_inet_address_new_from_bytes(address, G_SOCKET_FAMILY_IPV6);
}
