package channels

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
)

func TestDraftSerializesFinalWithInitialSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		var ops []string
		dest := DraftDestination{FinalRunes: 4000,
			Send: func(_ context.Context, text string) (DeliveryReceipt, error) {
				ops = append(ops, "send:"+text)
				close(started)
				<-release
				return DeliveryReceipt{MessageID: "msg", Status: DeliveryDelivered}, nil
			},
			Edit: func(_ context.Context, id, text string) error { ops = append(ops, id+":"+text); return nil },
		}
		d := NewDraftStreamController(context.Background(), dest, nil)
		d.Delta("short initial draft", false) // Fires on the fake clock's idle deadline.
		<-started
		d.Delta("uncommitted replacement", true)
		finished := make(chan error, 1)
		go func() {
			delivered, err := d.Finish("authoritative final", true)
			if !delivered && err == nil {
				err = errors.New("final not delivered")
			}
			finished <- err
		}()
		synctest.Wait()
		if len(ops) != 1 {
			t.Fatalf("overlapping operation: %v", ops)
		}
		close(release)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if _, err := d.Finish("second terminal", true); err != nil {
			t.Fatal(err)
		}
		if want := []string{"send:" + draftMarker + "\nshort initial draft", "msg:authoritative final"}; !reflect.DeepEqual(ops, want) {
			t.Fatalf("operations = %v", ops)
		}
	})
}

func TestDraftEmptyReplaceAndOversizedFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan string, 8)
		h := &draftTestHandle{events: events}
		e := &ExtensionHandle{handle: h, edits: true}
		dest, ok := e.DraftDestination("topic-42")
		if !ok {
			t.Fatal("receipt-backed thread not eligible")
		}
		d := NewDraftStreamController(context.Background(), dest, nil)
		d.Delta(strings.Repeat("x", 1500), false)
		if got := <-events; !strings.HasPrefix(got, "topic-42:"+draftMarker) {
			t.Fatal(got)
		}
		d.Delta("", true)
		d.Delta("fallback", false)
		if got := <-events; got != "thread-msg:"+draftMarker {
			t.Fatal(got)
		}
		if got := <-events; got != "thread-msg:"+draftMarker+"\nfallback" {
			t.Fatal(got)
		}
		delivered, err := d.Finish(strings.Repeat("z", 4001), true)
		if delivered || err != nil {
			t.Fatalf("oversized final did not delegate: %t %v", delivered, err)
		}
		if got := <-events; got != "deleted:thread-msg" {
			t.Fatal(got)
		}
	})
}

func TestDraftCancellationMarksInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		events := make(chan string, 2)
		h := &draftTestHandle{events: events}
		dest, _ := (&ExtensionHandle{handle: h, edits: true}).DraftDestination("thread")
		dest.Delete = nil
		d := NewDraftStreamController(ctx, dest, nil)
		d.Delta("partial", false)
		<-events
		cancel()
		if delivered, err := d.Finish("must not send", true); delivered || err != nil {
			t.Fatalf("canceled finish: %t %v", delivered, err)
		}
		if got := <-events; got != "thread-msg:[Draft interrupted]" {
			t.Fatal(got)
		}
	})
}

func TestDraftMissingReceiptPreventsResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sent := make(chan struct{})
		d := NewDraftStreamController(context.Background(), DraftDestination{FinalRunes: 4000,
			Send: func(context.Context, string) (DeliveryReceipt, error) {
				close(sent)
				return DeliveryReceipt{Status: DeliveryDelivered}, nil
			},
		}, nil)
		d.Delta("partial", false)
		<-sent
		if delivered, err := d.Finish("do not resend", true); delivered || !errors.Is(err, ErrDraftIndeterminate) {
			t.Fatalf("finish: %t %v", delivered, err)
		}
	})
}

func TestDraftRequiresAdvertisedEditsAndEffectiveReceipts(t *testing.T) {
	h := &draftTestHandle{}
	if _, ok := (&ExtensionHandle{handle: h}).DraftDestination("thread"); ok {
		t.Fatal("edit not advertised")
	}
	if _, ok := (&ExtensionHandle{handle: h, edits: true}).DraftDestination(""); ok {
		t.Fatal("no root receipt method")
	}
	if _, ok := (&ExtensionHandle{handle: &draftWrappedHandle{h}, edits: true}).DraftDestination("thread"); ok {
		t.Fatal("wrapper without safe optional methods")
	}
}

type draftWrappedHandle struct{ *draftTestHandle }

func (*draftWrappedHandle) DraftTextLimit(string) int { return 0 }

type draftTestHandle struct{ events chan string }

func (*draftTestHandle) ID() string { return "ch" }
func (*draftTestHandle) Close()     {}
func (*draftTestHandle) Send(context.Context, string) error {
	return errors.New("unexpected root send")
}
func (*draftTestHandle) DraftTextLimit(string) int { return 4000 }
func (h *draftTestHandle) SendInThreadWithReceipt(_ context.Context, threadID, text string) (DeliveryReceipt, error) {
	h.events <- threadID + ":" + text
	return DeliveryReceipt{MessageID: "thread-msg", Status: DeliveryDelivered}, nil
}
func (h *draftTestHandle) EditMessage(_ context.Context, id, text string) error {
	h.events <- id + ":" + text
	return nil
}
func (h *draftTestHandle) DeleteMessage(_ context.Context, id string) error {
	h.events <- "deleted:" + id
	return nil
}
