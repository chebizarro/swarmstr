package events

import (
	"encoding/json"
	"slices"
	"testing"

	"fiatjaf.com/nostr"
	"metiq/internal/testutil"
)

func signedDeclaration(t *testing.T, raw string) nostr.Event {
	t.Helper()
	var ev nostr.Event
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	ev.CreatedAt = nostr.Now()
	kp := testutil.NewTestKeyPair(t)
	if err := kp.Keyer.SignEvent(t.Context(), &ev); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(&nostr.EventEnvelope{SubscriptionID: new(string), Event: ev})
	if err != nil {
		t.Fatal(err)
	}
	env, err := nostr.ParseMessage(string(wire))
	if err != nil {
		t.Fatal(err)
	}
	return env.(*nostr.EventEnvelope).Event
}

func TestNIPA3PaymentTargetsWire(t *testing.T) {
	ev := signedDeclaration(t, `{"kind":10133,"content":"","tags":[["payto","bitcoin","bc1-example"],["payto","scruple","fixture-account"],["payto","new-network","opaque"],["payto","Invalid","wrong"],["payto","nano"]]}`)
	got, err := ParsePaymentTargets(ev)
	want := []PaymentTarget{{"bitcoin", "bc1-example"}, {"scruple", "fixture-account"}, {"new-network", "opaque"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
	ev.Tags[0][2] = "tampered"
	if _, err := ParsePaymentTargets(ev); err == nil {
		t.Fatal("accepted a tampered event")
	}
}

func TestNIPCDSlashCommandDefinitionWire(t *testing.T) {
	ev := signedDeclaration(t, `{"kind":31992,"content":"/ban","tags":[["d","example"],["command","ban"],["title","Ban"],["description","Moderation command"],["arg","user","pubkey","required","Who"],["arg","reason","text","optional","Why"],["s","kind:9"],["s","tag:h:group"]]}`)
	doc, err := ParseSlashCommandDefinition(ev)
	if err != nil || doc.Command != "ban" || doc.Identifier != "example" || doc.Title != "Ban" || len(doc.Arguments) != 2 || doc.Arguments[1][1] != "reason" || !slices.Equal(doc.Scopes, []string{"kind:9", "tag:h:group"}) {
		t.Fatalf("got %+v, %v", doc, err)
	}
	bad := signedDeclaration(t, `{"kind":31992,"content":"","tags":[["d","missing-title"],["command","ban"],["description","no title"]]}`)
	if _, err := ParseSlashCommandDefinition(bad); err == nil {
		t.Fatal("accepted incomplete definition")
	}
	ev.Sig = [64]byte{}
	if _, err := ParseSlashCommandDefinition(ev); err == nil {
		t.Fatal("accepted invalid signature")
	}
}
