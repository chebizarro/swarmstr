package relaychat_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"github.com/coder/websocket"
	"metiq/internal/nostr/nip46"
)

func TestNativeSigner(t *testing.T) {
	fixture := os.Getenv("METIQ_SIGNER_FIXTURE")
	if fixture == "" {
		t.Skip("run the Meson signer fixture")
	}
	for _, mode := range []string{"bunker", "invite", "reject", "closed"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel() // Failure watchdog; protocol frames drive completion.
			handler := keyer.NewPlainKeySigner(nostr.Generate())
			user := keyer.NewPlainKeySigner(nostr.Generate())
			invitation := make(chan string, 1)
			served := make(chan error, 1)
			var connections atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if connections.Add(1) != 1 {
					http.Error(w, "unexpected replay", http.StatusBadRequest)
					return
				}
				conn, err := websocket.Accept(w, req, nil)
				if err != nil {
					served <- err
					return
				}
				defer conn.CloseNow()
				conn.SetReadLimit(256 << 10)
				url := "ws://" + req.Host
				bunker, err := nip46.NewServer(ctx, nip46.ServerOptions{
					Handler: handler, User: user, Relays: []string{url},
					AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, secret string, perms nip46.PermissionSet, _ nip46.ClientMetadata) (nip46.PermissionSet, error) {
						if (mode != "invite" && secret != "fixture-secret") || perms.String() != "get_public_key,nip44_decrypt,nip44_encrypt,sign_event:13" {
							return perms, errors.New("wrong secret or permissions")
						}
						return perms, nil
					},
					AuthorizeOperation: func(_ context.Context, _ nostr.PubKey, method string, _ nostr.Kind) error {
						if mode == "bunker" && method == "get_public_key" {
							return nip46.AuthChallengeError{URL: "https://signer.invalid/approve"}
						}
						return nil
					},
				})
				if err == nil {
					err = signerScript(relayScript{ctx, conn}, url, mode, bunker, invitation)
				}
				served <- err
			}))
			defer server.Close()
			relay := "ws" + strings.TrimPrefix(server.URL, "http")
			peer, _ := handler.GetPublicKey(ctx)
			pk, _ := user.GetPublicKey(ctx)
			input := "bunker://" + peer.Hex() + "?relay=" + relay + "&secret=fixture-secret"
			if mode == "invite" {
				input = relay
			}
			cmd := exec.CommandContext(ctx, fixture, mode, input, pk.Hex())
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if mode == "invite" {
				scanner := bufio.NewScanner(stdout)
				if scanner.Scan() {
					invitation <- scanner.Text()
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Errorf("native fixture: %v", err)
			}
			select {
			case err := <-served:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("relay script did not finish")
			}
			if connections.Load() != 1 {
				t.Fatal("extra connect")
			}
		})
	}
}

func signerReq(r relayScript, peer, recipient string) (string, string, error) {
	f, err := r.read("REQ")
	if err != nil {
		return "", "", err
	}
	var id string
	var filter struct {
		Kinds   []int    `json:"kinds"`
		Authors []string `json:"authors"`
		P       []string `json:"#p"`
		Since   int64    `json:"since"`
		Limit   int      `json:"limit"`
	}
	if len(f) != 3 || json.Unmarshal(f[1], &id) != nil || id == "" || json.Unmarshal(f[2], &filter) != nil ||
		len(filter.Kinds) != 1 || filter.Kinds[0] != 24133 || len(filter.P) != 1 ||
		(recipient != "" && filter.P[0] != recipient) || filter.Limit != 64 || filter.Since < time.Now().Unix()-300 ||
		(peer == "" && len(filter.Authors) != 0) || (peer != "" && (len(filter.Authors) != 1 || filter.Authors[0] != peer)) {
		return "", "", fmt.Errorf("bad signer REQ: %s", f)
	}
	return id, filter.P[0], nil
}

func signerScript(r relayScript, url, mode string, bunker *nip46.Server, invitation <-chan string) error {
	peer := bunker.HandlerPubKey().Hex()
	firstAuthor := peer
	if mode == "invite" {
		firstAuthor = ""
	}
	sub, client, err := signerReq(r, firstAuthor, "")
	if err != nil {
		return err
	}
	if mode == "closed" {
		if err := r.write("CLOSED", sub, "restricted: fixture"); err != nil {
			return err
		}
		if err := r.closeSub(sub); err != nil {
			return err
		}
		return r.requireClose()
	}
	if err := r.write("CLOSED", sub, "auth-required: fixture"); err != nil {
		return err
	}
	if err := r.auth(url, client, "fixture-challenge", true); err != nil {
		return err
	}
	if err := r.closeSub(sub); err != nil {
		return err
	}
	sub, _, err = signerReq(r, firstAuthor, client)
	if err != nil {
		return err
	}
	if mode == "invite" {
		var uri string
		select {
		case uri = <-invitation:
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
		token, ev, err := bunker.HandleNostrConnectURL(r.ctx, uri)
		if err != nil {
			return err
		}
		if token.ClientPubKey.Hex() != client {
			return errors.New("QR key mismatch")
		}
		if err := r.write("EVENT", sub, ev); err != nil {
			return err
		}
		if err := r.write("EOSE", sub); err != nil {
			return err
		}
		if err := r.closeSub(sub); err != nil {
			return err
		}
		sub, _, err = signerReq(r, peer, client)
		if err != nil {
			return err
		}
	}
	if err := r.write("EOSE", sub); err != nil {
		return err
	}
	methods := []string{"connect", "get_public_key", "sign_event", "nip44_encrypt", "nip44_decrypt"}
	if mode == "invite" {
		methods = methods[1:]
	}
	for _, method := range methods {
		f, err := r.read("EVENT")
		if err != nil {
			return err
		}
		var ev nostr.Event
		if len(f) != 2 || json.Unmarshal(f[1], &ev) != nil || ev.PubKey.Hex() != client {
			return errors.New("invalid client EVENT")
		}
		request, reply, err := bunker.HandleEvent(r.ctx, ev)
		if err != nil || request.Method != method {
			return fmt.Errorf("want %s, got %s: %v", method, request.Method, err)
		}
		// Relay acknowledgement is distinct from an authenticated RPC reply.
		if err := r.write("EVENT", sub, reply); err != nil {
			return err
		}
		if err := r.write("EVENT", sub, reply); err != nil {
			return err
		}
		if err := r.write("OK", ev.ID.Hex(), mode != "reject", "fixture publish disposition"); err != nil {
			return err
		}
		if mode == "reject" {
			break
		}
		if mode == "bunker" && method == "get_public_key" {
			terminal, err := bunker.CompleteAuthorization(r.ctx, ev.PubKey, request.ID, bunker.UserPubKey().Hex(), nil)
			if err != nil {
				return err
			}
			if err := r.write("EVENT", sub, terminal); err != nil {
				return err
			}
		}
	}
	if err := r.closeSub(sub); err != nil {
		return err
	}
	return r.requireClose()
}
