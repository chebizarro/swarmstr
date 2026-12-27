/* Uses the facade for every client operation. Direct core validation is
 * used only as a test oracle for the returned signed event. */
#include <nostr/facade.h>
#include <nostr-event.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static void require(int ok, const char *step)
{
    if (!ok) { fprintf(stderr, "FAIL %s\n", step); exit(1); }
}

int main(int argc, char **argv)
{
    if (argc != 4) return 2;
    const char *mode = argv[1], *input = argv[2], *expected = argv[3];
    const char *permissions = "get_public_key,sign_event:1";
    const int closed = !strcmp(mode, "bunker-closed");
    NfSigner *signer = NULL;
    char *result = NULL;
    require(nf_abi_version() == NF_ABI_VERSION, "facade ABI");
    if (!strcmp(mode, "invite")) {
        require(nf_signer_invite(&input, 1, permissions, "Metiq fixture", &signer, &result) == NF_OK,
                "create invite");
        puts(result); /* Private pipe to the isolated fixture, never logged. */
        fflush(stdout);
        nf_free(result);
        require(nf_signer_await(signer, 6000, &result) == NF_OK && result, "accept invite");
    } else if (closed || !strcmp(mode, "bunker")) {
        require(nf_signer_bunker(input, NULL, closed ? 3000 : 6000, &signer) == NF_OK, "create bunker session");
        require(nf_signer_connect(signer, permissions, &result) == NF_OK && result, "connect bunker");
    } else {
        return 2;
    }
    nf_free(result);
    int identity = nf_signer_get_public_key(signer, &result);
    if (closed) {
        require(identity == NF_TRANSPORT && !result &&
                strstr(nf_last_error(), "restricted: signer subscription closed"), "terminal signer CLOSED reason");
    } else {
        require(identity == NF_OK && result && !strcmp(result, expected), "remote identity");
        nf_free(result);
        require(nf_signer_sign(signer, "{\"kind\":1,\"created_at\":1700000000,\"tags\":[],"
                                      "\"content\":\"loopback fixture\"}", &result) == NF_OK && result,
                "remote sign facade call");
        NostrEvent *event = nostr_event_new();
        require(event && nostr_event_deserialize_signed(event, result, NULL) == NOSTR_EVENT_VALIDATION_OK &&
                nostr_event_validate(event, NULL) == NOSTR_EVENT_VALIDATION_OK && !strcmp(event->pubkey, expected) &&
                event->kind == 1 && event->created_at == 1700000000 && !strcmp(event->content, "loopback fixture"),
                "validate fixture signature");
        nostr_event_free(event);
    }
    nf_free(result);
    nf_signer_free(signer);
    fprintf(stderr, "PASS facade signer %s\n", mode);
    return 0;
}
