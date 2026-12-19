package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"golang.org/x/term"
)

var (
	errChatSecretTTY         = errors.New("secret entry requires a terminal on stdin (without --non-tty)")
	errChatSecretInterrupted = errors.New("secret entry interrupted")
)

// chatSecretMode disables echo and returns the function restoring the old mode.
type chatSecretMode func() (func() error, error)

func terminalSecretMode(f *os.File) chatSecretMode {
	fd := int(f.Fd())
	if !term.IsTerminal(fd) {
		return nil
	}
	return func() (func() error, error) { return chatNoEcho(fd) }
}

type chatInput struct {
	requests chan chatReadRequest
	mode     chatSecretMode
}

type chatReadRequest struct {
	result chan chatLine
	masked chan chatMask
	read   chan bool
}

type chatMask struct {
	restore func() error
	err     error
}

type chatSingleByteReader struct{ io.Reader }

func (r chatSingleByteReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(1, len(p))])
}

// Only the owner reads stdin. On a terminal it reads exactly up to the
// requested newline, so no buffered input can cross into hidden entry.
func newChatInput(ctx context.Context, in io.Reader, mode chatSecretMode) *chatInput {
	input := &chatInput{requests: make(chan chatReadRequest), mode: mode}
	if mode != nil {
		in = chatSingleByteReader{in}
	}
	go func() {
		s := bufio.NewScanner(in)
		s.Buffer(make([]byte, 4096), 1<<20)
		scan := func() chatLine {
			if s.Scan() {
				return chatLine{text: s.Text()}
			}
			return chatLine{eof: true, err: s.Err()}
		}
		for {
			select {
			case <-ctx.Done():
				return
			case req := <-input.requests:
				if req.masked == nil {
					req.result <- scan()
					continue
				}
				restore, err := mode()
				if err != nil {
					req.masked <- chatMask{err: err}
					continue
				}
				restore = sync.OnceValue(restore)
				req.masked <- chatMask{restore: restore}
				var line chatLine
				if <-req.read {
					line = scan()
				}
				line.err = errors.Join(line.err, restore())
				req.result <- line
			}
		}
	}()
	return input
}

func (i *chatInput) line(ctx context.Context) <-chan chatLine {
	result := make(chan chatLine, 1)
	select {
	case i.requests <- chatReadRequest{result: result}:
	case <-ctx.Done():
	}
	return result
}

func (i *chatInput) secret(ctx context.Context, signals <-chan os.Signal, prompt func(), newline func()) (string, error) {
	if i.mode == nil {
		return "", errChatSecretTTY
	}
	req := chatReadRequest{result: make(chan chatLine, 1), masked: make(chan chatMask, 1), read: make(chan bool, 1)}
	select {
	case i.requests <- req:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-signals:
		return "", errChatSecretInterrupted
	}
	mask := <-req.masked
	if mask.err != nil {
		return "", fmt.Errorf("disable terminal echo: %w", mask.err)
	}

	select {
	case <-ctx.Done():
		req.read <- false
		return "", errors.Join(ctx.Err(), mask.restore())
	case <-signals:
		req.read <- false
		return "", errors.Join(errChatSecretInterrupted, mask.restore())
	default:
	}

	prompt()
	defer newline()
	req.read <- true
	select {
	case <-signals:
		// Stdin is process-owned and a console read need not be interruptible.
		// Restore synchronously even if the reader is still blocked; chat exits
		// without requesting another line from the owner.
		return "", errors.Join(errChatSecretInterrupted, mask.restore())
	case <-ctx.Done():
		return "", errors.Join(ctx.Err(), mask.restore())
	case line := <-req.result:
		if ctx.Err() != nil {
			return "", errors.Join(ctx.Err(), line.err)
		}
		select {
		case <-signals:
			return "", errors.Join(errChatSecretInterrupted, line.err)
		default:
		}
		if line.err != nil {
			return "", line.err
		}
		if line.eof {
			return "", errors.New("stdin closed during secret entry")
		}
		return line.text, nil
	}
}
