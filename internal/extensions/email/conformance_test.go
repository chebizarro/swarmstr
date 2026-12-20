package email

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestAdapterConformance(t *testing.T) {
	imap := conformtest.NewSocket(t, func(p *conformtest.LinePeer) error {
		if err := p.WriteLines("* OK IMAP fixture"); err != nil {
			return err
		}
		exchange := func(command string, response ...string) error {
			if err := p.Expect(command); err != nil {
				return err
			}
			return p.WriteLines(response...)
		}
		startIdle := func(tag string, exists bool) error {
			if err := exchange(tag+" IDLE", "+ idling"); err != nil {
				return err
			}
			if exists {
				if err := p.WriteLines("* 2 EXISTS"); err != nil {
					return err
				}
			}
			return exchange("DONE", tag+" OK IDLE terminated")
		}
		fetch := func(tag, uid, id string) error {
			message := "From: Alice <alice@example.test>\r\nSubject: Subject\r\nDate: Thu, 01 Jan 1970 00:02:03 +0000\r\nMessage-ID: <" + id + "@example.test>\r\n" +
				"Content-Type: multipart/mixed; boundary=part\r\n\r\n--part\r\nContent-Type: text/plain\r\n\r\nhello\r\n" +
				"--part\r\nContent-Type: image/jpeg\r\nContent-Disposition: attachment; filename=hello.txt\r\n" +
				"Content-Transfer-Encoding: base64\r\n\r\naGVsbG8=\r\n--part--\r\n"
			return exchange(tag+" UID FETCH "+uid+" (BODY.PEEK[])", fmt.Sprintf("* 1 FETCH (UID %s BODY[] {%d}\r\n%s)", uid, len(message), message), tag+" OK FETCH")
		}
		steps := []func() error{
			func() error { return exchange(`T0001 LOGIN "bot@example.test" "fixture"`, "T0001 OK LOGIN") },
			func() error {
				return exchange("T0002 CAPABILITY", "* CAPABILITY IMAP4rev1 IDLE", "T0002 OK CAPABILITY")
			},
			func() error { return exchange(`T0003 SELECT "INBOX"`, "* 0 EXISTS", "T0003 OK SELECT") },
			func() error { return exchange("T0004 UID SEARCH UNSEEN", "* SEARCH", "T0004 OK SEARCH") },
			func() error { return startIdle("T0005", true) },
			func() error { return exchange("T0006 UID SEARCH UNSEEN", "* SEARCH 11", "T0006 OK SEARCH") },
			func() error { return fetch("T0007", "11", "message") },
			func() error { return startIdle("T0008", true) },
			func() error { return exchange("T0009 UID SEARCH UNSEEN", "* SEARCH 12 13", "T0009 OK SEARCH") },
			func() error { return fetch("T0010", "12", "message") },
			func() error { return fetch("T0011", "13", "barrier") },
			func() error { return startIdle("T0012", false) },
			func() error { return exchange("T0013 LOGOUT", "* BYE", "T0013 OK LOGOUT") },
			p.EOF,
		}
		for _, step := range steps {
			if err := step(); err != nil {
				return err
			}
		}
		return nil
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	smtpDone := make(chan error, 1)
	go func() {
		for _, script := range []struct{ thread, media, reject bool }{{false, false, false}, {false, false, true}, {true, false, false}, {true, false, true}, {false, true, false}, {false, true, true}} {
			conn, err := ln.Accept()
			if err != nil {
				smtpDone <- err
				return
			}
			err = scriptSMTP(conn, script.thread, script.media, script.reject)
			conn.Close()
			if err != nil {
				smtpDone <- err
				return
			}
		}
		smtpDone <- nil
	}()
	want := sdk.InboundChannelMessage{SenderID: "alice@example.test", EventID: "<message@example.test>", ThreadID: "<message@example.test>", Text: "Subject\nhello", CreatedAt: 123}
	want.Attachments = []sdk.InboundAttachment{{Name: "hello.txt", MIME: "text/plain; charset=utf-8", Data: []byte("hello")}}
	next := want
	next.EventID = "<barrier@example.test>"
	next.ThreadID = next.EventID
	conformtest.RunStream(t, conformtest.StreamFixture{
		Plugin:       &EmailPlugin{imapDial: func(context.Context, string) (net.Conn, error) { return imap.Client, nil }},
		Config:       map[string]any{"imap_host": "fixture.invalid", "imap_user": "bot@example.test", "imap_pass": "fixture", "smtp_host": ln.Addr().String()},
		Capabilities: sdk.ChannelCapabilities{Threads: true, MultiAccount: true, Media: true, DirectTextMedia: true},
		Want:         want, Barrier: &next, Deliver: func(context.Context) {},
		Exercise: func(t *testing.T, name string, call func() error) {
			if name != "send" && name != "thread" && name != "media" {
				t.Fatalf("no SMTP script for %s", name)
			}
			if err := call(); err != nil {
				t.Fatal(err)
			}
			if err := call(); err == nil || !strings.Contains(err.Error(), "550 fixture recipient refused") {
				t.Fatalf("SMTP rejection not surfaced: %v", err)
			}
		},
		Closed: func(ctx context.Context) {
			imap.Closed(ctx)
			select {
			case err := <-smtpDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("SMTP scripts did not finish")
			}
		},
	})
}

func scriptSMTP(conn net.Conn, thread, media, reject bool) error {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	reply := func(msg string) error { _, err := io.WriteString(conn, msg+"\r\n"); return err }
	exchange := func(want, response string) error {
		got, err := r.ReadString('\n')
		if strings.TrimRight(got, "\r\n") != want || err != nil {
			return fmt.Errorf("SMTP got %q (%v), want %q", got, err, want)
		}
		return reply(response)
	}
	if err := reply("220 smtp fixture"); err != nil {
		return err
	}
	if err := exchange("EHLO localhost", "250-fixture\r\n250 AUTH PLAIN"); err != nil {
		return err
	}
	auth := base64.StdEncoding.EncodeToString([]byte("\x00bot@example.test\x00fixture"))
	if err := exchange("AUTH PLAIN "+auth, "235 accepted"); err != nil {
		return err
	}
	if err := exchange("MAIL FROM:<bot@example.test>", "250 ok"); err != nil {
		return err
	}
	if reject {
		return exchange("RCPT TO:<alice@example.test>", "550 fixture recipient refused")
	}
	if err := exchange("RCPT TO:<alice@example.test>", "250 ok"); err != nil {
		return err
	}
	if err := exchange("DATA", "354 send data"); err != nil {
		return err
	}
	var lines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "." {
			break
		}
		lines = append(lines, line)
	}
	if !strings.Contains(strings.Join(lines, "\n"), base64.StdEncoding.EncodeToString([]byte(conformtest.Text))) {
		return fmt.Errorf("SMTP DATA missing body: %q", lines)
	}
	if got := strings.Contains(strings.Join(lines, "\n"), "In-Reply-To: <message@example.test>"); got != thread {
		return fmt.Errorf("SMTP DATA thread header: %q", lines)
	}
	if media {
		body := strings.Join(lines, "\n")
		for _, expected := range []string{"Content-Type: multipart/mixed", "Content-Disposition: attachment; filename=fixture.txt", base64.StdEncoding.EncodeToString([]byte(conformtest.MediaBytes))} {
			if !strings.Contains(body, expected) {
				return fmt.Errorf("SMTP DATA missing %q: %q", expected, lines)
			}
		}
	}
	if err := reply("250 queued"); err != nil {
		return err
	}
	return exchange("QUIT", "221 bye")
}
