package conformtest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Socket scripts one in-memory byte stream. The peer must observe EOF itself;
// cleanup closes both ends only after the fixture has made its assertion.
type Socket struct {
	Client net.Conn
	t      *testing.T
	done   chan error
	fail   atomic.Bool
}

func NewSocket(t *testing.T, script func(*LinePeer) error) *Socket {
	t.Helper()
	client, peer := net.Pipe()
	s := &Socket{t: t, done: make(chan error, 1)}
	s.Client = &rejectingConn{Conn: client, fail: &s.fail}
	peer.SetDeadline(time.Now().Add(10 * time.Second))
	go func() { defer peer.Close(); s.done <- script(&LinePeer{Conn: peer, r: bufio.NewReader(peer)}) }()
	t.Cleanup(func() { client.Close(); peer.Close() })
	return s
}

type rejectingConn struct {
	net.Conn
	fail *atomic.Bool
}

var writeRejected = errors.New(rejected)

func (c *rejectingConn) Write(p []byte) (int, error) {
	if c.fail.Swap(false) {
		return 0, writeRejected
	}
	return c.Conn.Write(p)
}

func (s *Socket) ExerciseWrite(t *testing.T, name string, call func() error) {
	t.Helper()
	if name != "send" {
		t.Fatalf("no wire script for %s", name)
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
	s.fail.Store(true)
	if err := call(); !errors.Is(err, writeRejected) {
		t.Fatalf("write error not surfaced: %v", err)
	}
}

func (s *Socket) Closed(ctx context.Context) {
	s.t.Helper()
	select {
	case err := <-s.done:
		if err != nil {
			s.t.Fatal(err)
		}
	case <-ctx.Done():
		s.t.Fatalf("peer did not finish: %v", ctx.Err())
	}
}

// LinePeer is the server end of a scripted text protocol.
type LinePeer struct {
	net.Conn
	r *bufio.Reader
}

func (p *LinePeer) WriteLines(lines ...string) error {
	_, err := io.WriteString(p.Conn, strings.Join(lines, "\r\n")+"\r\n")
	return err
}
func (p *LinePeer) ReadLine() (string, error) {
	line, err := p.r.ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}
func (p *LinePeer) Expect(lines ...string) error {
	for _, want := range lines {
		got, err := p.ReadLine()
		if got != want || err != nil {
			return fmt.Errorf("wire line = %q (%v), want %q", got, err, want)
		}
	}
	return nil
}
func (p *LinePeer) EOF() error {
	if line, err := p.ReadLine(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("wire line = %q (%v), want EOF", line, err)
	}
	return nil
}
