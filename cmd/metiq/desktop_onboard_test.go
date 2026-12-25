package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
)

type desktopDetectFixture struct {
	t        *testing.T
	response string
	closed   bool
}

func (f *desktopDetectFixture) Close() { f.closed = true }
func (f *desktopDetectFixture) Call(_ context.Context, method string, p any) (json.RawMessage, error) {
	f.t.Helper()
	if method != methods.MethodSetupDetect || p != (methods.SetupTokenRequest{SetupToken: "fixture"}) {
		f.t.Fatal("resume did not use setup.detect")
	}
	return json.RawMessage(f.response), nil
}

func TestDesktopResumeFromDetect(t *testing.T) {
	for _, v := range []struct{ step, state string }{
		{"identity", `{"phase":"identity"}`},
		{"configuration", `{"phase":"identity","identity":{"public_key":"fixture"}}`},
		{"verifying", `{"phase":"prepared","identity":{"public_key":"fixture"},"prepared":true,"revision":"v2"}`},
		{"verifying", `{"phase":"verified","identity":{"public_key":"fixture"},"prepared":true,"can_activate":true,"revision":"v2"}`},
		{"verifying", `{"phase":"verified","identity":{"public_key":"fixture"},"prepared":true,"can_activate":true,"revision":"v2","providerCheck":{"status":"passed","revision":"v1"}}`},
		{"activating", `{"phase":"verified","identity":{"public_key":"fixture"},"prepared":true,"can_activate":true,"revision":"v2","providerCheck":{"status":"passed","revision":"v2"}}`},
		{"existing", `{"phase":"sealed","sealed":true}`},
	} {
		f := &desktopDetectFixture{t: t, response: v.state}
		before := &desktopOnboard{setup: f, setupToken: "fixture", phase: "discovering"}
		if err := before.detect(context.Background()); err != nil || before.phase != v.step {
			t.Fatalf("want %s, have %s, error %v", v.step, before.phase, err)
		}
		before.release()
		if !f.closed || before.setupToken != "" {
			t.Fatal("interrupt retained bootstrap authorization")
		}
		fresh := &desktopOnboard{setup: &desktopDetectFixture{t: t, response: v.state}, setupToken: "fixture", phase: "discovering"}
		if err := fresh.detect(context.Background()); err != nil || fresh.phase != v.step {
			t.Fatalf("relaunch want %s, have %s, error %v", v.step, fresh.phase, err)
		}
	}
}

func TestDesktopActivationRequiresCurrentLiveVerification(t *testing.T) {
	for _, check := range []string{`null`, `{"status":"failed","revision":"v2"}`, `{"status":"passed","revision":"v1"}`} {
		f := &desktopDetectFixture{t: t, response: `{"identity":{"public_key":"fixture"},"prepared":true,"can_activate":true,"revision":"v2","providerCheck":` + check + `}`}
		s := &desktopOnboard{setup: f, setupToken: "fixture", phase: "activating"}
		if s.activate(context.Background()) == nil {
			t.Fatalf("invalid verification %s authorized activation", check)
		}
	}
}

func TestDesktopMarkerBoundToStateIdentityRevisionAndNonce(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".metiq")
	nonce, err := desktopBinding()
	if err != nil {
		t.Fatal(err)
	}
	marker := desktopMarker{path, strings.Repeat("1", 64), "revision", nonce}
	if !marker.valid(path) || marker.valid(path+"-other") {
		t.Fatal("not bound to one state home")
	}
	marker.Revision = ""
	if marker.valid(path) {
		t.Fatal("accepted incomplete marker")
	}
}
