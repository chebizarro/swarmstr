// Package conformtest runs the shared channel adapter contract against fakes.
package conformtest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"metiq/internal/plugins/sdk"
)

const ChannelID = "conformance"
const Text = "outbound fixture"
const Edit = "edited fixture"
const Emoji = "👍"

type Request struct {
	Method, Path, BodyContains, Response string
}

type Fixture struct {
	// Reaction is the platform-specific reaction value. Blank means Unicode 👍.
	Reaction     string
	Plugin       sdk.ChannelPluginWithCapabilities
	Config       map[string]any
	Capabilities sdk.ChannelCapabilities
	// Install routes outbound requests to the fake before Connect or via the
	// returned binder (only for adapters that don't use HTTP during Connect).
	Install func(*http.Client) func(sdk.ChannelHandle)
	Webhook func(string, http.ResponseWriter, *http.Request)
	// A replay has the same message ID, not necessarily the same envelope ID.
	Inbound                                                      func(replay bool) *http.Request
	Want                                                         sdk.InboundChannelMessage
	Setup, InboundRequests, Teardown, Send, Edit, React, Unreact []Request
}

func Run(t *testing.T, f Fixture) {
	t.Helper()
	if got := f.Plugin.Capabilities(); got != f.Capabilities {
		t.Fatalf("capabilities = %+v, want %+v", got, f.Capabilities)
	}
	wire := &transport{t: t, pending: f.Setup}
	bind := f.Install(&http.Client{Transport: wire})
	var got []sdk.InboundChannelMessage
	h, err := f.Plugin.Connect(context.Background(), ChannelID, f.Config, func(m sdk.InboundChannelMessage) { got = append(got, m) })
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			wire.pending = f.Teardown
			wire.fail = false
			h.Close()
		}
	})
	wire.check()
	if bind != nil {
		bind(h)
	}
	if h.ID() != ChannelID {
		t.Fatalf("handle ID = %q", h.ID())
	}
	if err := sdk.ValidateChannelCapabilityContract(f.Capabilities, h); err != nil {
		t.Fatal(err)
	}
	deliver := func(replay bool, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		f.Webhook(ChannelID, w, f.Inbound(replay))
		if w.Code != status {
			t.Fatalf("webhook status = %d, want %d: %s", w.Code, status, w.Body.String())
		}
	}
	f.Want.ChannelID = ChannelID
	wire.pending = f.InboundRequests
	deliver(false, http.StatusOK)
	wire.check()
	if len(got) != 1 || got[0] != f.Want {
		t.Fatalf("inbound = %+v, want %+v", got, f.Want)
	}
	if f.Want.EventID != "" {
		deliver(true, http.StatusOK)
		if len(got) != 1 {
			t.Fatalf("message replay delivered again: %+v", got)
		}
	}
	ctx := sdk.WithChannelReplyTarget(context.Background(), f.Want.SenderID)
	reaction := f.Reaction
	if reaction == "" {
		reaction = Emoji
	}
	ops := []struct {
		name     string
		enabled  bool
		requests []Request
		call     func() error
	}{
		{"send", true, f.Send, func() error { return h.Send(ctx, Text) }},
		{"edit", f.Capabilities.Edit, f.Edit, func() error { return h.(sdk.EditHandle).EditMessage(ctx, f.Want.EventID, Edit) }},
		{"react", f.Capabilities.Reactions, f.React, func() error { return h.(sdk.ReactionHandle).AddReaction(ctx, f.Want.EventID, reaction) }},
		{"unreact", f.Capabilities.Reactions, f.Unreact, func() error { return h.(sdk.ReactionHandle).RemoveReaction(ctx, f.Want.EventID, reaction) }},
	}
	for _, op := range ops {
		if !op.enabled {
			continue
		}
		t.Run(op.name, func(t *testing.T) {
			if len(op.requests) == 0 {
				t.Fatal("advertised operation has no wire fixture")
			}
			wire.pending = op.requests
			if err := op.call(); err != nil {
				t.Fatal(err)
			}
			wire.check()
			wire.fail = true
			wire.pending = op.requests
			err := op.call()
			wire.fail = false
			wire.check()
			if err == nil || !strings.Contains(err.Error(), rejected) {
				t.Fatalf("transport failure not surfaced: %v", err)
			}
		})
	}
	wire.pending = f.Teardown
	h.Close()
	wire.check()
	closed = true
	h.Close()
	deliver(false, http.StatusNotFound)
	if len(got) != 1 {
		t.Fatalf("inbound after close: %+v", got)
	}
}

const rejected = "fixture transport rejected request"

type transport struct {
	t       *testing.T
	pending []Request
	fail    bool
}

func (x *transport) check() {
	x.t.Helper()
	if len(x.pending) != 0 {
		x.t.Fatalf("unused request expectations: %+v", x.pending)
	}
}

func (x *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if len(x.pending) == 0 {
		x.t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected fixture request")
	}
	want := x.pending[0]
	x.pending = x.pending[1:]
	if req.Method != want.Method || req.URL.Path != want.Path {
		x.t.Errorf("request = %s %s, want %s %s", req.Method, req.URL.Path, want.Method, want.Path)
	}
	if want.BodyContains != "" {
		if req.Body == nil {
			x.t.Error("missing request body")
		} else {
			body, err := io.ReadAll(req.Body)
			if err != nil || !strings.Contains(string(body), want.BodyContains) {
				x.t.Errorf("body = %q (%v), want substring %q", body, err, want.BodyContains)
			}
		}
	}
	if x.fail && len(x.pending) == 0 {
		return nil, errors.New(rejected)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(want.Response)), Request: req}, nil
}
