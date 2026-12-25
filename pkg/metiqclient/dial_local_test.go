package metiqclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDialLocalNeverFollowsRedirect(t *testing.T) {
	var followed atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	if c, err := DialLocal(context.Background(), Options{Endpoint: strings.Replace(redirect.URL, "http:", "ws:", 1)}); err == nil {
		c.Close()
		t.Fatal("redirector completed a gateway dial")
	}
	if followed.Load() {
		t.Fatal("local gateway dial followed a redirect")
	}
}

func TestLocalEndpointBoundaries(t *testing.T) {
	for _, value := range []string{"ws://localhost:8080/ws", "ws://192.0.2.2:8080/ws", "ws://127.0.0.1/ws", "ws://127.0.0.1:0/ws",
		"ws://127.0.0.1:8/ws?token=bad", "ws://evil@127.0.0.1:8/ws", "ws://[::1%25lo0]:8/ws"} {
		if LocalEndpoint(value) {
			t.Fatalf("admitted %s", value)
		}
	}
	for _, value := range []string{"ws://127.0.0.1:1/ws", "ws://[::1]:65535/ws"} {
		if !LocalEndpoint(value) {
			t.Fatalf("refused %s", value)
		}
	}
}
