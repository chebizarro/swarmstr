package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
)

func fixtureManagedPNG(t *testing.T) string {
	t.Helper()
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(imageBytes.Bytes())
}

func TestManagedAgentImages(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	img.SetNRGBA(1, 0, color.NRGBA{R: 255, A: 255})
	var wire bytes.Buffer
	if err := png.Encode(&wire, img); err != nil {
		t.Fatal(err)
	}
	wire.WriteString("untrusted trailing data")
	att := methods.AttachmentInput{Type: "image", MimeType: "image/png", Base64: base64.StdEncoding.EncodeToString(wire.Bytes())}
	refs, err := prepareManagedAgentImages(t.Context(), []methods.AttachmentInput{att})
	if err != nil || len(refs) != 1 || refs[0].Base64 == att.Base64 || refs[0].URL != "" || refs[0].MimeType != "image/png" {
		t.Fatalf("expected normalized inline PNG, got %d refs, err=%v", len(refs), err)
	}
	ctrl := agentRunController{inputImages: refs}
	primary := runtimeFunc(func(_ context.Context, turn agent.Turn) (agent.TurnResult, error) {
		if len(turn.Images) != 1 || turn.Images[0] != refs[0] {
			t.Error("normalized image did not reach the managed turn")
		}
		return agent.TurnResult{Text: "answer"}, nil
	})
	res := ctrl.runAgentTurnWithFallbacks(t.Context(), methods.AgentRequest{SessionID: "image-test", Message: "Describe this"}, primary, nil, nil, nil, nil)
	if res.Err != nil || res.Result == nil {
		t.Fatalf("managed turn: %v", res.Err)
	}

	for _, tc := range []struct {
		name  string
		input []methods.AttachmentInput
	}{
		{"count", []methods.AttachmentInput{att, att, att, att, att}},
		{"remote", []methods.AttachmentInput{{Type: "image", URL: "https://example.invalid/a.png", MimeType: "image/png"}}},
		{"bad base64", []methods.AttachmentInput{{Type: "image", Base64: "!", MimeType: "image/png"}}},
		{"wrong type", []methods.AttachmentInput{{Type: "image", Base64: att.Base64, MimeType: "image/jpeg"}}},
		{"PDF requires isolation", []methods.AttachmentInput{{Type: "pdf", Base64: att.Base64, MimeType: "application/pdf"}}},
		{"excess compressed bytes", []methods.AttachmentInput{{Type: "image", Base64: strings.Repeat("A", managedImageBytes*2), MimeType: "image/png"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if refs, err := prepareManagedAgentImages(t.Context(), tc.input); err == nil || refs != nil {
				t.Fatal("invalid input was not rejected atomically")
			}
		})
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := prepareManagedAgentImages(cancelled, []methods.AttachmentInput{att}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled admission: %v", err)
	}
}
