package terminal

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type nativeEvent struct {
	conn    string
	name    string
	payload any
}
type nativeEmitter chan nativeEvent

func (e nativeEmitter) EmitTo(conn, name string, payload any) bool {
	select {
	case e <- nativeEvent{conn, name, payload}:
		return true
	default:
		return false
	}
}

func TestTerminalBase64PreservesSplitUTF8(t *testing.T) {
	events := make(nativeEmitter, 4)
	m := NewManager(Options{Emitter: events, BufferLimit: 4})
	s := &session{id: "split", connID: "old", encoding: EncodingBase64}
	m.sessions[s.id] = s
	var got []byte
	for _, chunk := range [][]byte{{0xf0, 0x9f}, {0x92, 0xa9, 0xff}} {
		m.appendOutput(s, chunk)
		ev := <-events
		payload, ok := ev.payload.(Base64DataEvent)
		if !ok {
			t.Fatalf("wrong event: %+v", ev)
		}
		data, err := base64.StdEncoding.DecodeString(payload.DataBase64)
		if err != nil || !bytes.Equal(data, chunk) {
			t.Fatalf("data=%x err=%v", data, err)
		}
		got = append(got, data...)
		if payload.Offset != int64(len(got)) {
			t.Fatalf("offset=%d", payload.Offset)
		}
		raw, err := json.Marshal(payload)
		if err != nil || bytes.Contains(raw, []byte(`"seq"`)) || bytes.Contains(raw, []byte(`"data"`)) {
			t.Fatalf("wire=%s err=%v", raw, err)
		}
	}
	replay, ok := m.AttachEncoded("new", s.id, EncodingBase64)
	data, err := base64.StdEncoding.DecodeString(replay.BufferBase64)
	if !ok || err != nil || !bytes.Equal(data, got[1:]) || replay.Offset != 5 {
		t.Fatalf("replay=%+v, %v", replay, err)
	}
	if ev := <-events; ev.conn != "old" || ev.name != EventExit {
		t.Fatalf("takeover=%+v", ev)
	}
	m.appendOutput(s, []byte("x"))
	if ev := <-events; ev.conn != "new" || ev.payload.(Base64DataEvent).Offset != 6 {
		t.Fatalf("replay boundary=%+v", ev)
	}
}

func TestTerminalDetachedSessionReattaches(t *testing.T) {
	events := make(nativeEmitter, 32)
	m := NewManager(Options{Emitter: events, MaxSessions: 1})
	defer m.Shutdown()
	req := OpenRequest{ConnID: "old", Shell: "/bin/sh", Args: []string{"-c", `printf ready; IFS= read -r line; printf '[%s]' "$line"`}, Cwd: t.TempDir(), Encoding: EncodingBase64, DetachOnDisconnect: true}
	opened, err := m.Open(req)
	if err != nil {
		t.Fatal(err)
	}
	m.DropConnection("old")
	id := opened.SessionID
	rows := m.List()
	if len(rows) != 1 || rows[0].Attached || rows[0].Owner != "detached" || m.Write("old", id, "bad\n") {
		t.Fatalf("detached rows=%+v", rows)
	}
	if _, err := m.Open(req); !errors.Is(err, ErrLimit) {
		t.Fatalf("detached did not retain slot: %v", err)
	}
	replay, ok := m.AttachEncoded("new", id, EncodingBase64)
	if !ok || !m.List()[0].Attached || !m.Write("new", id, "hello\n") {
		t.Fatal("reattach failed")
	}
	output, err := base64.StdEncoding.DecodeString(replay.BufferBase64)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ev := <-events:
			if ev.conn != "new" {
				continue
			}
			if ev.name == EventExit {
				if !bytes.Contains(output, []byte("ready")) || !bytes.Contains(output, []byte("[hello]")) || m.Count() != 0 {
					t.Fatalf("output=%q count=%d", output, m.Count())
				}
				return
			}
			data, err := base64.StdEncoding.DecodeString(ev.payload.(Base64DataEvent).DataBase64)
			if err != nil {
				t.Fatal(err)
			}
			output = append(output, data...)
		case <-deadline.C:
			t.Fatalf("no terminal exit, output=%q", output)
		}
	}
}
