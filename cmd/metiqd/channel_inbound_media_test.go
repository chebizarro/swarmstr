package main

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/plugins/sdk"
)

func TestStageChannelAttachments(t *testing.T) {
	workspace := t.TempDir()
	text := stageChannelAttachments(context.Background(), workspace, sdk.InboundChannelMessage{
		Text: "caption",
		LoadAttachment: func(context.Context) (sdk.InboundAttachment, error) {
			return sdk.InboundAttachment{Name: "../../outside", MIME: "image/png", Data: []byte("%PDF-1.7")}, nil
		},
	})
	entries, err := os.ReadDir(filepath.Join(workspace, ".channel-attachments"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("staged entries %v: %v", entries, err)
	}
	rel := filepath.Join(".channel-attachments", entries[0].Name())
	path := filepath.Join(workspace, rel)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "%PDF-1.7" {
		t.Fatalf("staged bytes %q: %v", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, ".pdf") || info.Mode().Perm() != 0600 || !strings.Contains(text, rel+"; application/pdf; 8 bytes") || strings.Contains(text, "outside") {
		t.Fatalf("unsafe staging mode=%o text=%q", info.Mode().Perm(), text)
	}
}

func TestWAVVoiceMetadata(t *testing.T) {
	data := make([]byte, 48)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], 40)
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 8000)
	binary.LittleEndian.PutUint32(data[28:], 16000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], 4)
	binary.LittleEndian.PutUint16(data[46:], 32768)
	meta := wavVoiceMetadata(data)
	if meta.DurationSeconds != 2.0/8000 || len(meta.Waveform) != 2 || meta.Waveform[0] != 0 || meta.Waveform[1] != 255 {
		t.Fatalf("metadata = %+v", meta)
	}
	if got := wavVoiceMetadata(data[:47]); len(got.Waveform) != 0 {
		t.Fatalf("truncated WAV yielded metadata: %+v", got)
	}
}
