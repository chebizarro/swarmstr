package channels

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestDebouncer_SingleMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var got []string

		d := NewDebouncer(50*time.Millisecond, func(key string, msgs []string) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, msgs...)
		})

		d.Submit("ch:user", "hello")
		<-time.After(50 * time.Millisecond)
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || got[0] != "hello" {
			t.Fatalf("expected [hello], got %v", got)
		}
	})
}

func TestDebouncer_Coalesces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var calls [][]string
		snapshot := func() [][]string {
			mu.Lock()
			defer mu.Unlock()
			return append([][]string(nil), calls...)
		}

		d := NewDebouncer(80*time.Millisecond, func(key string, msgs []string) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, msgs)
		})

		// Submit three messages quickly; they should be coalesced into one flush.
		d.Submit("ch:user", "a")
		<-time.After(20 * time.Millisecond)
		d.Submit("ch:user", "b")
		<-time.After(20 * time.Millisecond)
		d.Submit("ch:user", "c")

		// The original deadline must not flush after later submissions reset it.
		<-time.After(40 * time.Millisecond)
		synctest.Wait()
		if got := snapshot(); len(got) != 0 {
			t.Fatalf("flushed at the original deadline: %v", got)
		}

		<-time.After(40 * time.Millisecond)
		synctest.Wait()

		got := snapshot()
		if len(got) != 1 {
			t.Fatalf("expected 1 flush call, got %d", len(got))
		}
		if len(got[0]) != 3 {
			t.Fatalf("expected 3 messages in flush, got %v", got[0])
		}
	})
}

func TestDebouncer_IndependentKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		flushed := map[string][]string{}

		d := NewDebouncer(50*time.Millisecond, func(key string, msgs []string) {
			mu.Lock()
			defer mu.Unlock()
			flushed[key] = msgs
		})

		d.Submit("ch:alice", "hello alice")
		d.Submit("ch:bob", "hello bob")

		<-time.After(50 * time.Millisecond)
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		if len(flushed["ch:alice"]) != 1 {
			t.Fatalf("alice: expected 1 message, got %v", flushed["ch:alice"])
		}
		if len(flushed["ch:bob"]) != 1 {
			t.Fatalf("bob: expected 1 message, got %v", flushed["ch:bob"])
		}
	})
}

func TestDebouncer_FlushAll(t *testing.T) {
	var mu sync.Mutex
	var got []string

	d := NewDebouncer(5*time.Second, func(key string, msgs []string) {
		mu.Lock()
		got = append(got, msgs...)
		mu.Unlock()
	})

	d.Submit("ch:user", "urgent")
	d.FlushAll() // should fire immediately without waiting 5s

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "urgent" {
		t.Fatalf("expected [urgent], got %v", got)
	}
}

func TestDebounceKey(t *testing.T) {
	k := DebounceKey("slack-general", "U12345")
	if k != "slack-general:U12345" {
		t.Fatalf("unexpected key: %s", k)
	}
}

func TestJoinMessages(t *testing.T) {
	joined := JoinMessages([]string{"hello", "world"})
	if joined != "hello\nworld" {
		t.Fatalf("unexpected join: %q", joined)
	}
}

func TestLifecycleRouteContracts_Fixtures(t *testing.T) {
	type fixtureCase struct {
		Name               string `json:"name"`
		ChannelID          string `json:"channel_id"`
		SenderID           string `json:"sender_id"`
		ThreadID           string `json:"thread_id"`
		ExpectedDebounce   string `json:"expected_debounce_key"`
		ExpectedSessionKey string `json:"expected_session_id"`
	}
	type fixtureFile struct {
		Cases []fixtureCase `json:"cases"`
	}

	raw, err := os.ReadFile(filepath.Join("testdata", "lifecycle_route_contracts.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fx fixtureFile
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}

	for _, tc := range fx.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			gotDebounce := DebounceKeyWithThread(tc.ChannelID, tc.SenderID, tc.ThreadID)
			if gotDebounce != tc.ExpectedDebounce {
				t.Fatalf("debounce key mismatch got=%q want=%q", gotDebounce, tc.ExpectedDebounce)
			}
			gotSession := SessionIDForMessage(tc.ChannelID, tc.SenderID, tc.ThreadID)
			if gotSession != tc.ExpectedSessionKey {
				t.Fatalf("session key mismatch got=%q want=%q", gotSession, tc.ExpectedSessionKey)
			}
		})
	}
}
