package tasks

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip59"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
)

func TestFleetArbiterNIP59IntentRoundTrip(t *testing.T) {
	ctx := context.Background()
	sender, arbiter := testTaskSigner(), testTaskSigner()
	senderPK, _ := sender.GetPublicKey(ctx)
	arbiterPK, _ := arbiter.GetPublicKey(ctx)
	rumor, err := makeArbiterIntent(time.Now(), senderPK, arbiterPK, "rpc-id", "task/claim", map[string]any{"task_id": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	wantTags := nostr.Tags{{"p", arbiterPK.Hex()}, {"method", "task/claim"}, {"domain", "task"}, {"op", "claim"}, {"schema", "cascadia.task.v1"}}
	if !reflect.DeepEqual(rumor.Tags, wantTags) || rumor.Kind != cascadia.CAS_INTENT || !rumor.CheckID() || rumor.Sig != [64]byte{} {
		t.Fatalf("invalid intent rumor: %s", rumor.String())
	}
	outer, err := wrapArbiterRumor(ctx, sender, arbiterPK, rumor)
	if err != nil {
		t.Fatal(err)
	}
	other, err := wrapArbiterRumor(ctx, sender, arbiterPK, rumor)
	if err != nil {
		t.Fatal(err)
	}
	if outer.Kind != nostr.KindGiftWrap || !outer.CheckID() || !outer.VerifySignature() ||
		outer.PubKey == senderPK || outer.PubKey == other.PubKey || !outer.Tags.ContainsAny("p", []string{arbiterPK.Hex()}) {
		t.Fatal("invalid or reused gift wrap")
	}
	sealJSON, err := arbiter.Decrypt(ctx, outer.Content, outer.PubKey)
	if err != nil {
		t.Fatal(err)
	}
	var seal nostr.Event
	if err := json.Unmarshal([]byte(sealJSON), &seal); err != nil {
		t.Fatal(err)
	}
	if seal.PubKey != senderPK || seal.Kind != nostr.KindSeal || len(seal.Tags) != 0 || !seal.CheckID() || !seal.VerifySignature() {
		t.Fatal("invalid sender seal")
	}
	got, err := arbiter.Decrypt(ctx, seal.Content, seal.PubKey)
	if err != nil {
		t.Fatal(err)
	}
	if got != rumor.String() {
		t.Fatalf("roundtrip changed original rumor: %s", got)
	}
}

func TestFleetArbiterNIP59ReplyAuthenticatesSealAndCorrelation(t *testing.T) {
	ctx := context.Background()
	client, arbiter, stranger := testTaskSigner(), testTaskSigner(), testTaskSigner()
	clientPK, _ := client.GetPublicKey(ctx)
	arbiterPK, _ := arbiter.GetPublicKey(ctx)
	now := time.Now()
	request, err := makeArbiterIntent(now, clientPK, arbiterPK, "request-1", "task/claim", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name            string
		signer          nostr.Keyer
		tags            nostr.Tags
		id              string
		ephemeral, want bool
	}{
		{"stored", arbiter, nostr.Tags{{"e", request.ID.Hex()}}, "request-1", false, true},
		{"ephemeral correlation", arbiter, nostr.Tags{{"correlation", "request-1"}}, "request-1", true, true},
		{"foreign seal claiming arbiter identity", stranger, nostr.Tags{{"e", request.ID.Hex()}}, "request-1", false, false},
		{"wrong JSON RPC id", arbiter, nostr.Tags{{"e", request.ID.Hex()}}, "request-2", false, false},
		{"no request reference", arbiter, nil, "request-1", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rumor := nostr.Event{
				Kind: cascadia.CAS_INTENT, PubKey: arbiterPK, CreatedAt: nostr.Timestamp(now.Unix()),
				Tags:    append(nostr.Tags{{"p", clientPK.Hex()}}, tt.tags...),
				Content: `{"jsonrpc":"2.0","id":"` + tt.id + `","result":{"status":"in_progress"}}`,
			}
			rumor.ID = rumor.GetID()
			wrap, err := nip59.GiftWrap(rumor, clientPK,
				func(plaintext string) (string, error) { return tt.signer.Encrypt(ctx, plaintext, clientPK) },
				func(seal *nostr.Event) error { return tt.signer.SignEvent(ctx, seal) },
				func(outer *nostr.Event) {
					if tt.ephemeral {
						outer.Kind = cascadia.NIP59_EPHEMERAL_GIFT_WRAP
					}
				})
			if err != nil {
				t.Fatal(err)
			}
			response, err := decodeArbiterReply(ctx, client, wrap, clientPK, arbiterPK, request.ID, "request-1", now)
			if (err == nil) != tt.want || (tt.want && response.Result.Status != "in_progress") {
				t.Fatalf("response=%+v err=%v want success=%t", response, err, tt.want)
			}
		})
	}
}
