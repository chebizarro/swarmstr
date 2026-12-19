package conformtest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

// Gateway runs a scripted WebSocket peer and a separately scripted HTTP API
// on loopback. The script may perform a protocol handshake before sending frames.
type Gateway struct {
	receive       http.HandlerFunc
	stop          chan struct{}
	accepted      atomic.Bool
	URL           string
	t             *testing.T
	path          string
	script        func(context.Context, *websocket.Conn) error
	start         chan context.Context
	peerClosed    chan struct{}
	mu            sync.Mutex
	api, teardown []Request
	reject        bool
}

func NewGateway(t *testing.T, path string, setup, teardown []Request, script func(context.Context, *websocket.Conn) error) *Gateway {
	t.Helper()
	g := &Gateway{stop: make(chan struct{}), t: t, path: path, script: script, api: setup, teardown: teardown, start: make(chan context.Context, 1), peerClosed: make(chan struct{})}
	return g.listen(t)
}

// NewLongPollGateway gives a vendor-imposed long-poll endpoint its own script.
func NewLongPollGateway(t *testing.T, path string, setup []Request, receive http.HandlerFunc) *Gateway {
	return (&Gateway{t: t, path: path, api: setup, receive: receive, stop: make(chan struct{})}).listen(t)
}

func (g *Gateway) listen(t *testing.T) *Gateway {
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	g.URL = srv.URL
	t.Cleanup(func() { close(g.stop); srv.Close() })
	return g
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == g.path {
		if g.receive != nil {
			g.receive(w, r)
			return
		}
		if g.accepted.Swap(true) {
			g.t.Error("unexpected second gateway connection")
			http.Error(w, "unexpected reconnect", 500)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			g.t.Errorf("accept gateway: %v", err)
			return
		}
		defer c.CloseNow()
		select {
		case ctx := <-g.start:
			if err := g.script(ctx, c); err != nil {
				g.t.Errorf("gateway script: %v", err)
				return
			}
			for {
				if _, _, err := c.Read(ctx); err != nil {
					if ctx.Err() != nil {
						g.t.Errorf("expected transport close: %v", ctx.Err())
						return
					}
					close(g.peerClosed)
					return
				}
			}
		case <-g.stop:
		case <-r.Context().Done():
		}
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	expected := &g.api
	if len(g.api) == 0 && len(g.teardown) > 0 && r.URL.Path == g.teardown[0].Path {
		expected = &g.teardown
	}
	if len(*expected) == 0 {
		g.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected fixture request", 500)
		return
	}
	want := (*expected)[0]
	*expected = (*expected)[1:]
	body, err := io.ReadAll(r.Body)
	if err != nil || r.Method != want.Method || !matchPath(r.URL.Path, want.Path) || !strings.Contains(string(body), want.BodyContains) {
		g.t.Errorf("request = %s %s %s (%v), want %+v", r.Method, r.URL.Path, body, err, want)
	}
	if g.reject && len(g.api) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"ok":false,"message":"`+rejected+`","error":{"message":"`+rejected+`"}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, strings.ReplaceAll(want.Response, "{fixture_host}", r.Host))
}

// Deliver releases the socket script after Connect has returned.
func (g *Gateway) Deliver(ctx context.Context) { g.start <- ctx }

func (g *Gateway) arm(t *testing.T, requests []Request, reject bool) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.api) != 0 {
		t.Fatalf("unused request expectations: %+v", g.api)
	}
	g.api, g.reject = requests, reject
}

func (g *Gateway) Exercise(ops map[string][]Request) func(*testing.T, string, func() error) {
	return func(t *testing.T, name string, call func() error) {
		reqs := ops[name]
		if len(reqs) == 0 {
			t.Fatal("advertised operation has no wire fixture")
		}
		g.arm(t, reqs, true)
		err := call()
		g.arm(t, reqs, false)
		if err == nil || (!strings.Contains(err.Error(), rejected) && !strings.Contains(err.Error(), "403")) {
			t.Errorf("transport rejection not surfaced: %v", err)
		}
		if err := call(); err != nil {
			t.Fatal(err)
		}
		g.arm(t, nil, false)
	}
}

func (g *Gateway) Closed(ctx context.Context) {
	g.t.Helper()
	if g.peerClosed != nil {
		select {
		case <-g.peerClosed:
		case <-ctx.Done():
			g.t.Fatalf("gateway peer did not disconnect: %v", ctx.Err())
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.api)+len(g.teardown) != 0 {
		g.t.Fatalf("unused requests: setup/operation=%+v teardown=%+v", g.api, g.teardown)
	}
}

// Client directs a hard-coded vendor HTTP API to this gateway, with no live
// fallback. WebSocket discovery or URL injection is still protocol-specific.
func (g *Gateway) Client() *http.Client {
	dest, err := url.Parse(g.URL)
	if err != nil {
		g.t.Fatal(err)
	}
	return &http.Client{Transport: rewriteTransport{dest}}
}

type rewriteTransport struct{ dest *url.URL }

func (x rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = x.dest.Scheme, x.dest.Host, x.dest.Host
	return http.DefaultTransport.RoundTrip(r)
}

func matchPath(path, want string) bool {
	if prefix, ok := strings.CutSuffix(want, "/*"); ok {
		rest, ok := strings.CutPrefix(path, prefix+"/")
		return ok && rest != "" && !strings.Contains(rest, "/")
	}
	return path == want
}
