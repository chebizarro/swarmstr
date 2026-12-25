package relaychat_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

// The same subprocess and frame helpers are used for both native hosts; the
// executable calls the pinned nostrc APIs, not the incumbent desktop adapters.
func TestNostrcQualificationLoopback(t *testing.T) {
	fixture := os.Getenv("METIQ_NOSTRC_FIXTURE")
	if fixture == "" {
		t.Skip("set METIQ_NOSTRC_FIXTURE to the pinned metiq-nostrc-loopback executable")
	}
	for _, mode := range []string{"relay", "bunker", "invite", "bunker-closed"} {
		t.Run(mode, func(t *testing.T) { qualifyNostrc(t, fixture, mode) })
	}
}

func qualifyNostrc(t *testing.T, fixture, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second) // failure watchdog only
	defer cancel()
	user := keyer.NewPlainKeySigner(nostr.Generate())
	pub, err := user.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peer := keyer.NewPlainKeySigner(nostr.Generate())
	peerPub, err := peer.GetPublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	invite := make(chan string, 1)
	cleaned := make(chan struct{})
	history := make(chan struct{})
	finished := make(chan error, 3)
	// These timestamps come from server-side wire milestones, not sleeps.
	backoff := make(chan time.Time, 2)
	var attempts, discoveries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if mode == "relay" && req.Header.Get("Accept") == "application/nostr+json" {
			discoveries.Add(1)
			w.Header().Set("Content-Type", "application/nostr+json")
			_, _ = fmt.Fprint(w, `{"supported_nips":[42],"limitation":{"auth_required":true}}`)
			return
		}
		n := attempts.Add(1)
		if mode == "relay" && n == 2 {
			if err := verifyReconnectDelay(ctx, backoff, 100*time.Millisecond); err != nil {
				finished <- err
				cancel()
			}
			backoff <- time.Now()
			http.Error(w, "fixture forces second backoff", http.StatusServiceUnavailable)
			return
		}
		err := func() error {
			if mode != "relay" && n != 1 || mode == "relay" && n > 3 {
				http.Error(w, "unexpected connection", http.StatusBadRequest)
				return fmt.Errorf("unexpected connection %d", n)
			}
			if n == 3 {
				if err := verifyReconnectDelay(ctx, backoff, 200*time.Millisecond); err != nil {
					return err
				}
			}
			conn, err := websocket.Accept(w, req, nil)
			if err != nil {
				return err
			}
			defer conn.CloseNow()
			r, url := relayScript{ctx, conn}, "ws://"+req.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
			if mode == "relay" {
				return qualifyRelay(r, url, n, user, pub, cleaned, history, backoff)
			}
			return qualifySigner(r, url, mode, peer, user, invite)
		}()
		finished <- err
		if err != nil {
			cancel()
		}
	}))
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	input := url
	if mode == "bunker" || mode == "bunker-closed" {
		input = "bunker://" + peerPub.Hex() + "?relay=" + url + "&secret=fixture-secret"
	}
	cmd := exec.CommandContext(ctx, fixture, mode, input, pub.Hex())
	cmd.Env = append(os.Environ(), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	cmd.Stderr = os.Stderr
	if mode == "invite" || mode == "relay" {
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := startQualificationProbe(ctx, cmd, mode, cleaned); err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(stdout)
		if scanner.Scan() {
			if mode == "invite" {
				invite <- scanner.Text() // Never print the URI or its secret.
			} else if scanner.Text() == "history complete" {
				close(history)
			} else {
				cancel()
			}
		}
	} else if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("native probe: %v", err)
	}
	want := int32(1)
	if mode == "relay" {
		want = 3
		if got := discoveries.Load(); got != 1 {
			t.Errorf("NIP-11 document fetches: got %d, want 1", got)
		}
	}
	if got := attempts.Load(); got != want {
		t.Errorf("relay dials: got %d, want %d", got, want)
	}
	wantResults := int32(1)
	if mode == "relay" && attempts.Load() >= 3 {
		wantResults = 2
	}
	for i := int32(0); i < wantResults && attempts.Load() != 0; i++ {
		select {
		case err := <-finished:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			select {
			case err := <-finished:
				if err != nil {
					t.Error(err)
				}
			default:
				t.Error("relay transcript did not finish")
			}
			return
		}
	}
}

func verifyReconnectDelay(ctx context.Context, milestones <-chan time.Time, minimum time.Duration) error {
	select {
	case start := <-milestones:
		if elapsed := time.Since(start); elapsed < minimum {
			return fmt.Errorf("reconnect after %s, backoff must be at least %s", elapsed, minimum)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func startQualificationProbe(ctx context.Context, cmd *exec.Cmd, mode string, cleaned <-chan struct{}) error {
	if mode != "relay" {
		return cmd.Start()
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return err
	}
	go func() {
		defer stdin.Close()
		select {
		case <-cleaned:
			_, _ = stdin.Write([]byte{'\n'})
		case <-ctx.Done():
		}
	}()
	return nil
}

func qualificationREQ(r relayScript, pub nostr.PubKey) (string, error) {
	frame, err := r.read("REQ")
	if err != nil {
		return "", err
	}
	var id string
	var f nostr.Filter
	if len(frame) != 3 || json.Unmarshal(frame[1], &id) != nil || id == "" || json.Unmarshal(frame[2], &f) != nil {
		return "", errors.New("malformed qualification REQ")
	}
	if len(f.Authors) != 1 || f.Authors[0] != pub || len(f.Kinds) != 1 || f.Kinds[0] != 1 || f.Limit != 8 || f.Since < nostr.Now()-120 || f.Since > nostr.Now() {
		return "", errors.New("unscoped qualification REQ")
	}
	return id, nil
}

func readQualificationEvent(r relayScript, frameType string) (nostr.Event, error) {
	f, err := r.read(frameType)
	var ev nostr.Event
	if err == nil && (len(f) != 2 || json.Unmarshal(f[1], &ev) != nil || !ev.CheckID() || !ev.VerifySignature()) {
		err = fmt.Errorf("invalid signed %s", frameType)
	}
	return ev, err
}

func qualifyRelay(r relayScript, url string, n int32, author nostr.Keyer, pub nostr.PubKey, cleaned chan<- struct{}, history <-chan struct{}, backoff chan<- time.Time) error {
	sub, err := qualificationREQ(r, pub)
	if err != nil {
		return err
	}
	if n == 1 {
		if err := r.write("CLOSED", sub, "auth-required: subscribe"); err != nil {
			return err
		}
		ev, err := readQualificationEvent(r, "EVENT")
		if err != nil {
			return err
		}
		if ev.Kind != 1 || ev.Content != "w57 publication" {
			return errors.New("unexpected publication")
		}
		if err := r.write("OK", ev.ID.Hex(), false, "auth-required: publish"); err != nil {
			return err
		}
		if err := r.write("AUTH", "w57-challenge"); err != nil {
			return err
		}
		auth, err := readQualificationEvent(r, "AUTH")
		if err != nil {
			return err
		}
		if auth.Kind != 22242 || auth.PubKey != ev.PubKey || !tagged(auth.Tags, "relay", url) ||
			!tagged(auth.Tags, "challenge", "w57-challenge") || auth.CreatedAt < nostr.Now()-120 || auth.CreatedAt > nostr.Now() {
			return errors.New("invalid NIP-42 challenge response")
		}
		if err := r.write("OK", auth.ID.Hex(), true, "auth accepted"); err != nil {
			return err
		}
		sub, err = qualificationREQ(r, pub)
		if err != nil {
			return err
		}
		republished, err := readQualificationEvent(r, "EVENT")
		if err != nil {
			return err
		}
		if republished.ID != ev.ID {
			return errors.New("retry changed event ID")
		}
		if err := r.write("OK", ev.ID.Hex(), true, "stored: fixture"); err != nil {
			return err
		}
	}
	prefix := "history"
	if n == 3 {
		prefix = "reconnect"
	}
	for _, content := range []string{prefix, prefix + " tail"} {
		ev := nostr.Event{Kind: 1, Content: content, CreatedAt: nostr.Now()}
		if err := author.SignEvent(r.ctx, &ev); err != nil {
			return err
		}
		if err := r.write("EVENT", sub, ev); err != nil {
			return err
		}
		if content == prefix {
			if err := r.write("EVENT", sub, ev); err != nil {
				return err
			}
		}
	}
	if err := r.write("EOSE", sub); err != nil {
		return err
	}
	if n == 1 {
		ev := nostr.Event{Kind: 1, Content: "realtime", CreatedAt: nostr.Now()}
		if err := author.SignEvent(r.ctx, &ev); err != nil {
			return err
		}
		if err := r.write("EVENT", sub, ev); err != nil {
			return err
		}
		select {
		case <-history:
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
		backoff <- time.Now()
		return nil // Drop the socket after EOSE; the client owns the reconnect policy.
	}
	if err := r.closeSub(sub); err != nil {
		return err
	}
	close(cleaned)
	return qualifyDisconnect(r, "")
}

// A native teardown can retire the transport without a close handshake. Still
// require transport retirement, and refuse an extra publication or REQ.
func qualifyDisconnect(r relayScript, sub string) error {
	_, data, err := r.conn.Read(r.ctx)
	if err == nil && sub != "" {
		var frame []string
		if json.Unmarshal(data, &frame) != nil || len(frame) != 2 || frame[0] != "CLOSE" || frame[1] != sub {
			return errors.New("unexpected frame during signer teardown")
		}
		_, _, err = r.conn.Read(r.ctx)
	}
	if err == nil || r.ctx.Err() != nil {
		return errors.New("expected native transport retirement")
	}
	return nil
}

func qualifySigner(r relayScript, url, mode string, peer, user nostr.Keyer, invite <-chan string) error {
	bunker, err := nip46.NewServer(r.ctx, nip46.ServerOptions{
		Handler: peer, User: user, Relays: []string{url},
		AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, secret string, perms nip46.PermissionSet, _ nip46.ClientMetadata) (nip46.PermissionSet, error) {
			if mode != "invite" && secret != "fixture-secret" || perms.String() != "get_public_key,sign_event:1" {
				return perms, errors.New("invalid fixture authorization")
			}
			return perms, nil
		},
	})
	if err != nil {
		return err
	}
	frame, err := r.read("REQ")
	if err != nil {
		return err
	}
	var sub string
	var filter nostr.Filter
	if len(frame) != 3 || json.Unmarshal(frame[1], &sub) != nil || sub == "" || json.Unmarshal(frame[2], &filter) != nil ||
		len(filter.Kinds) != 1 || filter.Kinds[0] != 24133 || len(filter.Tags["p"]) != 1 {
		return errors.New("unscoped signer REQ")
	}
	methods := []string{"get_public_key", "sign_event"}
	if mode == "invite" {
		var uri string
		select {
		case uri = <-invite:
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
		token, ev, err := bunker.HandleNostrConnectURL(r.ctx, uri)
		if err != nil {
			return errors.New("signer rejected isolated invite")
		}
		if token.ClientPubKey.Hex() != filter.Tags["p"][0] {
			return errors.New("invite recipient mismatch")
		}
		if err := r.write("EVENT", sub, ev); err != nil {
			return err
		}
	} else {
		methods = append([]string{"connect"}, methods...)
	}
	if err := r.write("EOSE", sub); err != nil {
		return err
	}
	for _, method := range methods {
		ev, err := readQualificationEvent(r, "EVENT")
		if err != nil {
			return err
		}
		if ev.PubKey.Hex() != filter.Tags["p"][0] {
			return errors.New("unexpected signer client")
		}
		request, reply, err := bunker.HandleEvent(r.ctx, ev)
		if err != nil || request.Method != method {
			return fmt.Errorf("signer expected %s", method)
		}
		if err := r.write("OK", ev.ID.Hex(), true, "stored: fixture"); err != nil {
			return err
		}
		if mode == "bunker-closed" && method == "get_public_key" {
			// The relay accepted the publication, but terminates the reply
			// subscription without delivering the signer response.
			if err := r.write("CLOSED", sub, "restricted: signer subscription closed"); err != nil {
				return err
			}
			return qualifyDisconnect(r, sub)
		}
		if err := r.write("EVENT", sub, reply); err != nil {
			return err
		}
	}
	return qualifyDisconnect(r, sub)
}
