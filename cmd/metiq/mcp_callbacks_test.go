package main

import (
	"context"
	"io"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	mcppkg "metiq/internal/mcp"
)

func TestMCPElicitationURLRequiresExplicitOpen(t *testing.T) {
	for _, tt := range []struct {
		line, action string
		opened       int
	}{{"\n", "cancel", 0}, {"decline\n", "decline", 0}, {"open\n", "accept", 1}} {
		opened := 0
		prompt := &sdk.ElicitParams{Mode: "url", URL: "https://example.org/approval"}
		ui := terminalMCPUI{in: strings.NewReader(tt.line), out: io.Discard, openURL: func(_ context.Context, url string) error {
			if url != prompt.URL {
				t.Errorf("unexpected URL: %q", url)
			}
			opened++
			return nil
		}}
		res, err := ui.Elicit(t.Context(), mcppkg.CallbackIdentity{}, prompt)
		if err != nil || res.Action != tt.action || opened != tt.opened {
			t.Fatalf("action %q: %+v opened=%d err=%v", tt.line, res, opened, err)
		}
	}
}
