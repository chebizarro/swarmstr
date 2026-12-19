package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestChatInputHiddenLine(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hidden := false
	input := newChatInput(ctx, strings.NewReader("/answer q\n secret \nnext\n"), func() (func() error, error) {
		hidden = true
		return func() error { hidden = false; return nil }, nil
	})
	if line := <-input.line(ctx); line.text != "/answer q" {
		t.Fatalf("command = %+v", line)
	}
	got, err := input.secret(ctx, nil, func() {
		if !hidden {
			t.Error("echo was not disabled before showing the prompt")
		}
	}, func() {})
	if err != nil || got != " secret " || hidden {
		t.Fatalf("hidden answer mismatch or echo not restored (err=%v, hidden=%t)", err, hidden)
	}
	if line := <-input.line(ctx); line.text != "next" {
		t.Fatalf("next command = %+v", line)
	}
}

func TestChatInputHiddenCancellation(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		name := "context"
		if interrupt {
			name = "interrupt"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			restored := make(chan struct{})
			signals := make(chan os.Signal, 1)
			input := newChatInput(ctx, r, func() (func() error, error) {
				return func() error { close(restored); return nil }, nil
			})
			want := error(context.Canceled)
			if interrupt {
				want = errChatSecretInterrupted
			}
			_, err := input.secret(ctx, signals, func() {
				if interrupt {
					signals <- os.Interrupt
				} else {
					cancel()
				}
			}, func() {})
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			select {
			case <-restored:
			default:
				t.Fatal("returned before echo was restored")
			}
		})
	}
}

func TestChatInputNonTTYRefusesSecret(t *testing.T) {
	input := newChatInput(t.Context(), strings.NewReader("ordinary line\n"), nil)
	_, err := input.secret(t.Context(), nil, func() { t.Error("showed secret prompt") }, func() {})
	if !errors.Is(err, errChatSecretTTY) {
		t.Fatalf("expected TTY refusal, got %v", err)
	}
	if line := <-input.line(t.Context()); line.text != "ordinary line" {
		t.Fatalf("non-TTY refusal consumed input: %+v", line)
	}
}
