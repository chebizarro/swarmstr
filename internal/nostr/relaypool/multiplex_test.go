package relaypool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type scriptedRelay struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
	url  string
}

func (r scriptedRelay) read() (string, []json.RawMessage) {
	var frame []json.RawMessage
	var label string
	if err := wsjson.Read(r.ctx, r.conn, &frame); err != nil {
		r.t.Errorf("read client frame: %v", err)
		return "", nil
	}
	if len(frame) < 2 || json.Unmarshal(frame[0], &label) != nil {
		r.t.Errorf("bad client frame: %s", frame)
		return "", nil
	}
	return label, frame
}

func (r scriptedRelay) send(fields ...any) bool {
	if err := wsjson.Write(r.ctx, r.conn, fields); err != nil {
		r.t.Errorf("send %v: %v", fields, err)
		return false
	}
	return true
}

func (r scriptedRelay) drain() {
	for {
		var frame []json.RawMessage
		if wsjson.Read(r.ctx, r.conn, &frame) != nil {
			return
		}
		if len(frame) != 2 || string(frame[0]) != `"CLOSE"` {
			r.t.Errorf("unexpected extra client frame: %s", frame)
			return
		}
	}
}

func mockPool(t *testing.T, ctx context.Context, serve func(scriptedRelay, int32)) (*Pool, string, *atomic.Int32) {
	t.Helper()
	var accepts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		serve(scriptedRelay{t, ctx, conn, "ws://" + r.Host}, accepts.Add(1))
	}))
	t.Cleanup(server.Close)
	p := NewPool()
	t.Cleanup(func() { p.Close("test cleanup") })
	return p, "ws" + server.URL[4:], &accepts
}

func fixtureEvent(t *testing.T, kind nostr.Kind, ts nostr.Timestamp, content string) nostr.Event {
	t.Helper()
	evt := nostr.Event{Kind: kind, CreatedAt: ts, Content: content}
	if err := evt.Sign(nostr.Generate()); err != nil {
		t.Fatal(err)
	}
	return evt
}

func checkEvent(t *testing.T, ctx context.Context, sub *Subscription, want nostr.Event) {
	t.Helper()
	select {
	case got, ok := <-sub.Events:
		if !ok || got.ID != want.ID {
			t.Fatalf("event got %v (open=%t), want %v", got.ID, ok, want.ID)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func readRequests(t *testing.T, r scriptedRelay, n int) map[nostr.Kind][]json.RawMessage {
	t.Helper()
	reqs := make(map[nostr.Kind][]json.RawMessage)
	for range n {
		label, frame := r.read()
		var f nostr.Filter
		if label != "REQ" || len(frame) != 3 || json.Unmarshal(frame[2], &f) != nil || len(f.Kinds) != 1 {
			t.Errorf("expected scoped REQ, got %s", frame)
			return nil
		}
		if _, exists := reqs[f.Kinds[0]]; exists {
			t.Errorf("repeated REQ for kind %d", f.Kinds[0])
			return nil
		}
		reqs[f.Kinds[0]] = frame
	}
	return reqs
}

func TestPoolMultiplexesSubscriptionsAndPublishes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	const n, m = 6, 7
	values := make([]nostr.Event, n)
	for i := range values {
		values[i] = fixtureEvent(t, nostr.Kind(i+1), nostr.Now(), "inbound")
	}
	ready := make(chan struct{})
	exited := make(chan struct{})
	p, url, accepts := mockPool(t, ctx, func(r scriptedRelay, attempt int32) {
		if attempt != 1 {
			t.Errorf("extra connection %d", attempt)
			r.drain()
			return
		}
		defer close(exited)
		reqs := readRequests(t, r, n)
		if reqs == nil {
			return
		}
		// Leave all subscription consumers blocked while the reader routes OKs.
		for i, value := range values {
			req := reqs[nostr.Kind(i+1)]
			if !r.send("EVENT", req[1], value) || !r.send("EOSE", req[1]) {
				return
			}
		}
		close(ready)
		var incoming []nostr.Event
		for range m {
			label, frame := r.read()
			var evt nostr.Event
			if label != "EVENT" || len(frame) != 2 || json.Unmarshal(frame[1], &evt) != nil {
				t.Errorf("expected publish EVENT: %s", frame)
				return
			}
			incoming = append(incoming, evt)
		}
		// Reverse ordering tests correlation by event ID rather than FIFO.
		for i := len(incoming) - 1; i >= 0; i-- {
			if !r.send("OK", incoming[i].ID.Hex(), true, incoming[i].Content) {
				return
			}
		}
		r.drain()
	})
	subs := make([]*Subscription, n)
	for i := range subs {
		endpoint := url
		if i%2 == 1 {
			endpoint += "/"
		} // normalized URLs share the same socket
		subs[i] = p.SubscribeRelay(ctx, endpoint, nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(i + 1)}})
	}
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Publish to both spellings, concurrently with each other and all subs.
	results := make([]chan PublishResult, m)
	for i := range results {
		evt := fixtureEvent(t, 42, nostr.Now(), fmt.Sprintf("stored: %d", i))
		results[i] = p.PublishMany(ctx, []string{url, url + "/"}, evt)
	}
	for i, ch := range results {
		result, ok := <-ch
		if !ok || result.Error != nil || result.Message != fmt.Sprintf("stored: %d", i) {
			t.Fatalf("publish %d: %+v", i, result)
		}
		if _, ok := <-ch; ok {
			t.Fatal("duplicate URL caused duplicate publish")
		}
	}
	for i, sub := range subs {
		checkEvent(t, ctx, sub, values[i])
		select {
		case <-sub.EndOfStoredEvents:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("accepted %d sockets, want one", got)
	}
	p.Close("verify synchronous teardown")
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, sub := range subs {
		if _, ok := <-sub.Events; ok {
			t.Fatal("subscription survived Pool.Close")
		}
	}
}

func TestPoolReconnectResubscribesFromEachCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ts := nostr.Now() - 60
	first := []nostr.Event{fixtureEvent(t, 1, ts, "one"), fixtureEvent(t, 2, ts+20, "two")}
	next := []nostr.Event{fixtureEvent(t, 1, ts+1, "new one"), fixtureEvent(t, 2, ts+21, "new two")}
	publishRead := make(chan struct{})
	p, url, accepts := mockPool(t, ctx, func(r scriptedRelay, attempt int32) {
		if attempt > 2 {
			t.Errorf("extra reconnect %d", attempt)
			r.drain()
			return
		}
		reqs := readRequests(t, r, 2)
		if reqs == nil {
			return
		}
		for i, evt := range first {
			req := reqs[evt.Kind]
			var f nostr.Filter
			_ = json.Unmarshal(req[2], &f)
			want := ts - 100
			if attempt == 2 {
				want = evt.CreatedAt - 2
			}
			if f.Since != want {
				t.Errorf("generation %d kind %d since=%d, want %d", attempt, evt.Kind, f.Since, want)
			}
			if !r.send("EVENT", req[1], evt) {
				return
			} // overlap replay on generation 2
			if attempt == 2 && !r.send("EVENT", req[1], next[i]) {
				return
			}
			if !r.send("EOSE", req[1]) {
				return
			}
		}
		if attempt == 1 {
			label, frame := r.read()
			if label != "EVENT" {
				t.Errorf("expected pending EVENT: %s", frame)
				return
			}
			close(publishRead)
		}
		r.drain()
	})
	subs := make([]*Subscription, len(first))
	for i, evt := range first {
		subs[i] = p.SubscribeRelay(ctx, url, nostr.Filter{Kinds: []nostr.Kind{evt.Kind}, Since: ts - 100})
	}
	for i, sub := range subs {
		checkEvent(t, ctx, sub, first[i])
		select {
		case <-sub.EndOfStoredEvents:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	pending := p.PublishMany(ctx, []string{url}, fixtureEvent(t, 3, ts, "unacknowledged"))
	select {
	case <-publishRead:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Inject failure on the client side; the mock never initiates a close.
	e := p.endpoint(url)
	e.mu.Lock()
	old := e.conn
	e.mu.Unlock()
	if old == nil {
		t.Fatal("first connection disappeared")
	}
	old.cancel()
	result, ok := <-pending
	if !ok || result.Error == nil || !strings.Contains(result.Error.Error(), "disconnected") {
		t.Fatalf("pending publish did not fail on disconnect: %+v", result)
	}
	for i, sub := range subs {
		checkEvent(t, ctx, sub, next[i])
	}
	if got := accepts.Load(); got != 2 {
		t.Fatalf("accepted %d sockets, want two generations", got)
	}
}

func TestPoolSingleflightAuthAcrossPublishAndSubscribe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	const n, m = 4, 5
	var signed atomic.Int32
	sk := nostr.Generate()
	p, url, accepts := mockPool(t, ctx, func(r scriptedRelay, attempt int32) {
		if attempt != 1 {
			t.Errorf("extra AUTH connection %d", attempt)
			r.drain()
			return
		}
		var reqs [][]json.RawMessage
		var publishes []nostr.Event
		for range n + m {
			label, frame := r.read()
			switch label {
			case "REQ":
				reqs = append(reqs, frame)
			case "EVENT":
				var evt nostr.Event
				if json.Unmarshal(frame[1], &evt) != nil {
					t.Error("invalid publish")
					return
				}
				publishes = append(publishes, evt)
			default:
				t.Errorf("unexpected initial frame %s", frame)
				return
			}
		}
		if len(reqs) != n || len(publishes) != m {
			t.Errorf("got %d REQ and %d EVENT", len(reqs), len(publishes))
			return
		}
		for _, req := range reqs {
			if !r.send("CLOSED", req[1], "auth-required: authenticate", 1) {
				return
			}
		}
		for _, evt := range publishes {
			if !r.send("OK", evt.ID.Hex(), false, "auth-required: authenticate") {
				return
			}
		}
		if !r.send("AUTH", "one challenge") {
			return
		}
		label, frame := r.read()
		var auth nostr.Event
		if label != "AUTH" || json.Unmarshal(frame[1], &auth) != nil || !auth.CheckID() || !auth.VerifySignature() ||
			auth.Kind != nostr.KindClientAuthentication || !auth.Tags.ContainsAny("challenge", []string{"one challenge"}) ||
			!auth.Tags.ContainsAny("relay", []string{r.url}) || len(auth.Tags) != 2 {
			t.Errorf("expected one signed AUTH: %s", frame)
			return
		}
		if !r.send("OK", nostr.ZeroID.Hex(), true, "unrelated") || !r.send("OK", auth.ID.Hex(), true, "") {
			return
		}
		filters := make(map[string]string)
		for _, req := range reqs {
			filters[string(req[2])] = string(req[1])
		}
		byID := make(map[nostr.ID]bool)
		for _, evt := range publishes {
			byID[evt.ID] = true
		}
		for range n + m {
			label, frame := r.read()
			switch label {
			case "REQ":
				key := string(frame[2])
				if id := filters[key]; id == "" || id == string(frame[1]) {
					t.Errorf("invalid retry REQ: %s", frame)
					return
				}
				delete(filters, key)
				if !r.send("EOSE", frame[1]) {
					return
				}
			case "EVENT":
				var evt nostr.Event
				if json.Unmarshal(frame[1], &evt) != nil || !byID[evt.ID] {
					t.Errorf("invalid retry EVENT: %s", frame)
					return
				}
				delete(byID, evt.ID)
				if !r.send("OK", evt.ID.Hex(), true, "accepted") {
					return
				}
			default:
				t.Errorf("expected app retry, got %s", frame)
				return
			}
		}
		r.drain()
	})
	p.AuthRequiredHandler = func(_ context.Context, e *nostr.Event) error { signed.Add(1); return e.Sign(sk) }
	var subs []*Subscription
	for i := range n {
		subs = append(subs, p.SubscribeRelay(ctx, url, nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(i + 1)}}))
	}
	var results []chan PublishResult
	for i := range m {
		results = append(results, p.PublishMany(ctx, []string{url}, fixtureEvent(t, 42, nostr.Now(), fmt.Sprint(i))))
	}
	for _, sub := range subs {
		select {
		case <-sub.EndOfStoredEvents:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for _, ch := range results {
		v, ok := <-ch
		if !ok || v.Error != nil || v.Message != "accepted" {
			t.Fatalf("AUTH publish: %+v", v)
		}
	}
	if signed.Load() != 1 || accepts.Load() != 1 {
		t.Fatalf("AUTH signatures=%d sockets=%d", signed.Load(), accepts.Load())
	}
}

func TestPoolRetiresIdleSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	accepted := make(chan int32, 2)
	p, url, accepts := mockPool(t, ctx, func(r scriptedRelay, generation int32) {
		select {
		case accepted <- generation:
		case <-ctx.Done():
			return
		}
		r.drain()
	})
	checkAccept := func(want int32) {
		select {
		case got := <-accepted:
			if got != want {
				t.Fatalf("socket generation %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := p.CheckRelay(ctx, url); err != nil {
		t.Fatal(err)
	}
	checkAccept(1)
	endpoint := p.endpoint(url)
	endpoint.mu.Lock()
	idle := endpoint.conn
	endpoint.mu.Unlock()
	idle.mu.Lock()
	if idle.users != 0 || idle.idle == nil {
		idle.mu.Unlock()
		t.Fatal("unused socket has no idle timer")
	}
	idle.idle.Reset(0) // Deliver the idle deadline without waiting a minute.
	idle.mu.Unlock()
	select {
	case <-idle.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := p.CheckRelay(ctx, url); err != nil {
		t.Fatal(err)
	}
	checkAccept(2)
	if got := accepts.Load(); got != 2 {
		t.Fatalf("got %d socket accepts, want two", got)
	}
}
