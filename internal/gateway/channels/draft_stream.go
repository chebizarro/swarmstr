package channels

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ThreadSendReceiptHandle sends to a specific thread and returns an editable message ID.
type ThreadSendReceiptHandle interface {
	SendInThreadWithReceipt(ctx context.Context, threadID, text string) (DeliveryReceipt, error)
}

// DeleteMessageHandle is optional; without it a draft is marked incomplete.
type DeleteMessageHandle interface {
	DeleteMessage(ctx context.Context, eventID string) error
}

// ErrDraftIndeterminate means a preview might have been delivered. Do not resend.
var ErrDraftIndeterminate = errors.New("draft delivery indeterminate")

const draftIOTimeout = 5 * time.Second
const draftMarker = "[Draft — incomplete]"

// DraftDestination binds all operations to the same effective account and destination.
type DraftDestination struct {
	Send       func(context.Context, string) (DeliveryReceipt, error)
	Edit       func(context.Context, string, string) error
	Delete     func(context.Context, string) error
	FinalRunes int
}

type draftTerminal struct {
	text   string
	commit bool
}

// DraftStreamController coalesces the latest desired preview. Only its worker
// touches the platform; producer callbacks never wait for network I/O.
type DraftStreamController struct {
	mu        sync.Mutex
	text      string
	pending   int
	clear     bool
	updated   time.Time
	terminal  *draftTerminal
	wake      chan struct{}
	done      chan struct{}
	delivered bool
	err       error
}

func NewDraftStreamController(ctx context.Context, dest DraftDestination, allowPreview func(string) bool) *DraftStreamController {
	d := &DraftStreamController{wake: make(chan struct{}, 1), done: make(chan struct{})}
	go d.run(ctx, dest, allowPreview)
	return d
}

// Delta applies the run's ordered append/replace contract. Even an empty
// replacement invalidates the old draft before the next attempt is displayed.
func (d *DraftStreamController) Delta(text string, replace bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.terminal != nil || (text == "" && !replace) {
		return
	}
	if replace {
		d.text = ""
		d.pending = 0
		d.clear = d.clear || text == ""
	}
	// Preview storage is bounded independently of the authoritative final text.
	next := truncateDraft(d.text+text, 3900)
	if next == d.text && !replace {
		return
	}
	d.text = next
	d.pending += utf8.RuneCountInString(text)
	d.updated = time.Now()
	d.notify()
}

func (d *DraftStreamController) notify() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Finish chooses the terminal disposition once. False/nil means the existing
// full delivery path may proceed (when committing); any error forbids resend.
func (d *DraftStreamController) Finish(text string, commit bool) (bool, error) {
	d.mu.Lock()
	if d.terminal == nil {
		d.terminal = &draftTerminal{text, commit}
		d.notify()
	}
	d.mu.Unlock()
	timer := time.NewTimer(5 * draftIOTimeout)
	defer timer.Stop()
	select {
	case <-d.done:
		return d.delivered, d.err
	case <-timer.C:
		return false, fmt.Errorf("%w: worker did not settle", ErrDraftIndeterminate)
	}
}

func (d *DraftStreamController) run(ctx context.Context, dest DraftDestination, allowPreview func(string) bool) {
	defer close(d.done)
	const minChars, idle = 1500, time.Second // blockStreamingCoalesceDefaults
	var id, shown string
	for {
		d.mu.Lock()
		if ctx.Err() != nil && d.terminal == nil {
			d.terminal = &draftTerminal{}
		}
		terminal := d.terminal
		clear, pending, remaining := d.clear, d.pending, time.Until(d.updated.Add(idle))
		ready := pending > 0 && (pending >= minChars || remaining <= 0)
		preview := d.text
		if clear {
			d.clear = false
		}
		if ready {
			d.pending = 0
		}
		d.mu.Unlock()

		edit := func(parent context.Context, text string) error {
			op, cancel := context.WithTimeout(parent, draftIOTimeout)
			defer cancel()
			return dest.Edit(op, id, text)
		}
		if clear && id != "" && shown != draftMarker && ctx.Err() == nil && (terminal == nil || terminal.commit) {
			if err := edit(ctx, draftMarker); err == nil {
				shown = draftMarker
			}
		}
		if terminal != nil {
			if id == "" {
				return
			}
			cleanup := context.WithoutCancel(ctx)
			if terminal.commit && ctx.Err() == nil && strings.TrimSpace(terminal.text) != "" && utf8.RuneCountInString(terminal.text) <= dest.FinalRunes {
				if err := edit(ctx, terminal.text); err == nil {
					d.delivered = true
					return
				} else {
					d.err = fmt.Errorf("%w: final edit: %v", ErrDraftIndeterminate, err)
				}
			}
			if dest.Delete != nil {
				op, cancel := context.WithTimeout(cleanup, draftIOTimeout)
				err := dest.Delete(op, id)
				cancel()
				if err == nil {
					return
				}
			}
			marker := draftMarker
			if !terminal.commit || ctx.Err() != nil {
				marker = "[Draft interrupted]"
			}
			if err := edit(cleanup, marker); err != nil && d.err == nil && (!terminal.commit || ctx.Err() != nil) {
				d.err = fmt.Errorf("%w: could not retract or mark preview: %v", ErrDraftIndeterminate, err)
			}
			return
		}
		if ready && ctx.Err() == nil && strings.TrimSpace(preview) != "" && (allowPreview == nil || allowPreview(preview)) {
			preview = draftMarker + "\n" + truncateDraft(preview, dest.FinalRunes-utf8.RuneCountInString(draftMarker)-1)
			if id == "" {
				op, cancel := context.WithTimeout(ctx, draftIOTimeout)
				receipt, err := dest.Send(op, preview)
				cancel()
				if err != nil || receipt.Status != DeliveryDelivered || strings.TrimSpace(receipt.MessageID) == "" {
					d.mu.Lock()
					if d.terminal == nil {
						d.terminal = &draftTerminal{}
					}
					d.mu.Unlock()
					d.err = fmt.Errorf("%w: initial send had no usable receipt (status=%s, error=%v)", ErrDraftIndeterminate, receipt.Status, err)
					return
				}
				id, shown = receipt.MessageID, preview
			} else if shown != preview {
				if err := edit(ctx, preview); err == nil {
					shown = preview
				}
			}
		}
		if clear || ready {
			continue
		}
		var timer *time.Timer
		var idleC <-chan time.Time
		if pending > 0 {
			timer = time.NewTimer(remaining)
			idleC = timer.C
		}
		select {
		case <-d.wake:
		case <-idleC:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func truncateDraft(s string, max int) string {
	if max <= 0 {
		return ""
	}
	for i := range s {
		if max == 0 {
			return s[:i]
		}
		max--
	}
	return s
}
