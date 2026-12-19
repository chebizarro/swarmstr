package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

// Only called after channel admission. Remote names are display metadata,
// never paths. Files live in the receiving agent's workspace.
func stageChannelAttachments(ctx context.Context, workspace string, msg sdk.InboundChannelMessage) string {
	attachments := msg.Attachments
	text := msg.Text
	if msg.LoadAttachment != nil {
		att, err := msg.LoadAttachment(ctx)
		if err != nil {
			// Avoid logging signed URLs or media credentials.
			log.Printf("channel attachment download failed channel=%s", msg.ChannelID)
			text += "\n[Attachment unavailable]"
		} else {
			attachments = append(attachments, att)
		}
	}
	if len(attachments) == 0 {
		return text
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return text + "\n[Attachment staging unavailable]"
	}
	defer root.Close()
	const dir = ".channel-attachments"
	if err := root.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return text + "\n[Attachment staging unavailable]"
	}
	remaining := channels.DefaultMaxMediaBytes
	for _, att := range attachments[:min(len(attachments), channels.MaxMediaItems)] {
		if len(att.Data) == 0 || len(att.Data) > remaining {
			continue
		}
		remaining -= len(att.Data)
		mime := http.DetectContentType(att.Data)
		ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "application/pdf": ".pdf", "audio/mpeg": ".mp3", "audio/wave": ".wav", "application/ogg": ".ogg"}[mime]
		path := filepath.Join(dir, rand.Text()+ext)
		f, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			text += "\n[Attachment staging unavailable]"
			continue
		}
		_, writeErr := f.Write(att.Data)
		closeErr := f.Close()
		if writeErr != nil || closeErr != nil {
			_ = root.Remove(path)
			text += "\n[Attachment staging unavailable]"
			continue
		}
		text += fmt.Sprintf("\n[Channel attachment: %s; %s; %d bytes]", filepath.ToSlash(path), strings.SplitN(mime, ";", 2)[0], len(att.Data))
	}
	return text
}
