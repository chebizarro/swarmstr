package runtime

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip44"
	"fiatjaf.com/nostr/nip59"
)

const privateMessageVectors = "../../../docs/protocols/schema/gateway-v4/vectors/private_message.json"

type privateMessageVector struct {
	Name            string      `json:"name"`
	Profile         string      `json:"profile"`
	RejectAt        string      `json:"reject_at"`
	EphemeralSecret string      `json:"ephemeral_secret"`
	SealNonce       string      `json:"seal_nonce"`
	WrapNonce       string      `json:"wrap_nonce"`
	RumorJSON       string      `json:"rumor_json"`
	SealJSON        string      `json:"seal_json"`
	Wrap            nostr.Event `json:"wrap"`
}

type privateMessageDocument struct {
	Version         int                    `json:"schema_version"`
	Now             int64                  `json:"now"`
	SenderSecret    string                 `json:"sender_secret"`
	RecipientSecret string                 `json:"recipient_secret"`
	Cases           []privateMessageVector `json:"cases"`
}

func vectorOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Assemble frozen envelopes with the daemon's pinned Nostr primitives. Its
// production GiftWrap helper chooses the ephemeral key and outer nonce itself.
func makePrivateMessageVectors(t *testing.T) privateMessageDocument {
	const now = 1760000000
	sender, recipient := nostr.SecretKey{31: 2}, nostr.SecretKey{31: 1}
	senderPK, recipientPK := nostr.GetPublicKey(sender), nostr.GetPublicKey(recipient)
	doc := privateMessageDocument{Version: 1, Now: now, SenderSecret: hex.EncodeToString(sender[:]), RecipientSecret: hex.EncodeToString(recipient[:])}
	cases := []struct{ profile, reject string }{
		{"chat_input", ""}, {"chat_run", ""}, {"nip17", ""},
		{"chat_input", "seal_signature"}, {"chat_run", "wrap_signature"},
		{"chat_run", "seal_tags"}, {"chat_run", "rumor_author"},
		{"nip17", "rumor_author"}, {"nip17", "rumor_recipient"},
	}
	for i, c := range cases {
		ephemeral := nostr.SecretKey{31: byte(3 + i)}
		sealNonce, wrapNonce := [32]byte{31: byte(2*i + 1)}, [32]byte{31: byte(2*i + 2)}
		tags := nostr.Tags{{"p", recipientPK.Hex()}}
		rumor := nostr.Event{Kind: 14, PubKey: senderPK, CreatedAt: now, Tags: tags, Content: "hello ☃"}
		switch c.profile {
		case "chat_input":
			rumor.Kind, rumor.Content = KindRemoteChatInput, `{"v":1,"message_id":"m01","session":"session-a","text":"hello ☃"}`
		case "chat_run":
			rumor.Kind, rumor.Content = KindRemoteChatRun, `{"v":1,"message_id":"m01","session":"session-a","run_id":"r01","seq":1,"state":"final","text":"hello ☃"}`
		}
		if c.reject == "rumor_author" {
			rumor.PubKey = nostr.GetPublicKey(ephemeral)
		}
		if c.reject == "rumor_recipient" {
			rumor.Tags = nostr.Tags{{"p", nostr.GetPublicKey(ephemeral).Hex()}}
		}
		rumor.ID = rumor.GetID()
		rumorJSON := rumor.String()
		sealKey, err := nip44.GenerateConversationKey(recipientPK, sender)
		vectorOK(t, err)
		cipher, err := nip44.Encrypt(rumorJSON, sealKey, nip44.WithCustomNonce(sealNonce[:]))
		vectorOK(t, err)
		seal := nostr.Event{Kind: 13, CreatedAt: now - 900, Tags: nostr.Tags{}, Content: cipher}
		if c.reject == "seal_tags" {
			seal.Tags = tags
		}
		vectorOK(t, seal.Sign(sender))
		if c.reject == "seal_signature" {
			seal.Sig[0] ^= 1
		}
		sealJSON := seal.String()
		wrapKey, err := nip44.GenerateConversationKey(recipientPK, ephemeral)
		vectorOK(t, err)
		cipher, err = nip44.Encrypt(sealJSON, wrapKey, nip44.WithCustomNonce(wrapNonce[:]))
		vectorOK(t, err)
		wrap := nostr.Event{Kind: 1059, CreatedAt: now - 1800, Tags: tags, Content: cipher}
		vectorOK(t, wrap.Sign(ephemeral))
		if c.reject == "wrap_signature" {
			wrap.Sig[0] ^= 1
		}
		name := c.profile + "/valid"
		if c.reject != "" {
			name = c.profile + "/" + c.reject
		}
		doc.Cases = append(doc.Cases, privateMessageVector{name, c.profile, c.reject, hex.EncodeToString(ephemeral[:]), hex.EncodeToString(sealNonce[:]), hex.EncodeToString(wrapNonce[:]), rumorJSON, sealJSON, wrap})
	}
	return doc
}

func TestPrivateMessageVectors(t *testing.T) {
	doc := makePrivateMessageVectors(t)
	rendered, err := json.MarshalIndent(doc, "", "  ")
	vectorOK(t, err)
	rendered = append(rendered, '\n')
	if os.Getenv("METIQ_REGENERATE_PRIVATE_MESSAGE_VECTORS") == "1" {
		vectorOK(t, os.WriteFile(privateMessageVectors, rendered, 0644))
	}
	actual, err := os.ReadFile(privateMessageVectors)
	vectorOK(t, err)
	if string(actual) != string(rendered) {
		t.Fatal("private_message.json differs from deterministic Go vectors")
	}
	vectorOK(t, json.Unmarshal(actual, &doc))
	secret, err := hex.DecodeString(doc.RecipientSecret)
	vectorOK(t, err)
	signer := keyer.NewPlainKeySigner([32]byte(secret))
	recipient := nostr.GetPublicKey([32]byte(secret))
	now := time.Unix(doc.Now, 0)
	chat := RemoteChatTransport{Keyer: signer, PubKey: recipient}
	bus := NIP17Bus{public: recipient}
	for _, v := range doc.Cases {
		t.Run(v.Name, func(t *testing.T) {
			var seal, rumor nostr.Event
			vectorOK(t, json.Unmarshal([]byte(v.SealJSON), &seal))
			vectorOK(t, json.Unmarshal([]byte(v.RumorJSON), &rumor))
			if v.Profile == "chat_input" {
				got, err := chat.receive(t.Context(), v.Wrap, now)
				if (err != nil) != (v.RejectAt != "") || (err == nil && got.ID != rumor.ID) {
					t.Fatalf("daemon chat ingress: %s, %v", got.ID.Hex(), err)
				}
			}
			if v.RejectAt == "wrap_signature" {
				if !v.Wrap.CheckID() || v.Wrap.VerifySignature() {
					t.Fatal("negative must have valid ID and invalid signature")
				}
				return
			}
			vectorOK(t, bus.validateGiftWrapEvent(v.Wrap, now))
			for _, layer := range []struct {
				event nostr.Event
				plain string
			}{{v.Wrap, v.SealJSON}, {seal, v.RumorJSON}} {
				plain, err := signer.Decrypt(t.Context(), layer.event.Content, layer.event.PubKey)
				vectorOK(t, err)
				if plain != layer.plain {
					t.Fatal("decrypted bytes differ")
				}
			}
			got, err := unwrapApplicationRumor(t.Context(), signer, v.Wrap, func(ts nostr.Timestamp) bool { return chatTimestampValid(ts, now, remoteChatWrapWindow) })
			switch v.RejectAt {
			case "seal_signature", "seal_tags", "rumor_author":
				if err == nil {
					t.Fatal("strict envelope accepted invalid case")
				}
			default:
				vectorOK(t, err)
				if got.ID != rumor.ID || got.Kind != rumor.Kind {
					t.Fatal("unwrapped rumor differs")
				}
			}
			switch v.Profile {
			case "chat_run":
				vectorOK(t, validateRemoteChatRumor(rumor))
			case "nip17":
				// The generic DM ingress canonicalizes author and ID in GiftUnwrap.
				// Measure that behavior separately from strict author binding above.
				dm, err := nip59.GiftUnwrap(v.Wrap, func(pk nostr.PubKey, ciphertext string) (string, error) {
					return signer.Decrypt(t.Context(), ciphertext, pk)
				})
				vectorOK(t, err)
				if dm.PubKey != seal.PubKey || !dm.CheckID() {
					t.Fatal("generic DM did not canonicalize to verified seal author")
				}
				if v.RejectAt == "rumor_author" && (dm.PubKey == rumor.PubKey || dm.ID == rumor.ID) {
					t.Fatal("generic DM preserved the mismatched wire author or ID")
				}
				err = bus.validateRumorEvent(dm, now)
				if (err != nil) != (v.RejectAt == "rumor_recipient") {
					t.Fatalf("daemon NIP-17 ingress: %v", err)
				}
				if v.RejectAt == "" && dm.ID != rumor.ID {
					t.Fatal("valid DM ID changed")
				}
			}
		})
	}
}
