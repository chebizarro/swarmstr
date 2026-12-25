package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// --desktop-handoff=<parent-read-end in child>,<frame-write-end in child>
// takes two explicitly inherited anonymous pipe ends. The first pipe carries
// no data: its parent-side writer is a lifetime lease. The other carries at
// most two versioned newline-delimited JSON frames (512 bytes each).
type desktopHandoff struct {
	lifetime, frames *os.File
	ready            bool
}

type desktopHandoffFrame struct {
	Version    int    `json:"version"`
	Type       string `json:"type"`
	Endpoint   string `json:"endpoint,omitempty"`
	SetupToken string `json:"setupToken,omitempty"`
	Code       string `json:"code,omitempty"`
}

func openDesktopHandoff(value string) (*desktopHandoff, error) {
	left, right, ok := strings.Cut(value, ",")
	r, err1 := strconv.ParseUint(left, 10, strconv.IntSize)
	w, err2 := strconv.ParseUint(right, 10, strconv.IntSize)
	if !ok || err1 != nil || err2 != nil || r < 3 || w < 3 || r == w {
		return nil, errors.New("desktop handoff requires two distinct inherited pipe ends")
	}
	lifetime, err := desktopPipe(uintptr(r), false)
	if err != nil {
		return nil, err
	}
	frames, err := desktopPipe(uintptr(w), true)
	if err != nil {
		lifetime.Close()
		return nil, err
	}
	return &desktopHandoff{lifetime: lifetime, frames: frames}, nil
}

func (h *desktopHandoff) watch(cancel func()) {
	// EOF, an I/O failure, or unexpected parent data all relinquish ownership.
	var b [1]byte
	_, _ = h.lifetime.Read(b[:])
	cancel()
}

func (h *desktopHandoff) send(kind, addr, path, token, code string) error {
	frame := desktopHandoffFrame{Version: 1, Type: kind, SetupToken: token, Code: code}
	if addr != "" {
		frame.Endpoint = (&url.URL{Scheme: "ws", Host: addr, Path: path}).String()
	}
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if len(data) >= 512 {
		return errors.New("desktop handoff frame exceeds limit")
	}
	n, err := h.frames.Write(append(data, '\n'))
	if err == nil && n != len(data)+1 {
		err = io.ErrShortWrite
	}
	if kind == "gateway" && err == nil {
		h.ready = true
		_ = h.frames.Close()
	}
	return err
}

type desktopStartupFailure int
