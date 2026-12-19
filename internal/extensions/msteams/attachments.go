package msteams

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"strings"

	"metiq/internal/extensions/channelmedia"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

type teamsAttachment struct {
	ContentType string          `json:"contentType,omitempty"`
	ContentURL  string          `json:"contentUrl,omitempty"`
	Name        string          `json:"name,omitempty"`
	Content     json.RawMessage `json:"content,omitempty"`
}

func teamsAttachmentFromActivity(activity botFrameworkActivity) (teamsAttachment, bool) {
	if len(activity.Attachments) == 0 {
		return teamsAttachment{}, false
	}
	att := activity.Attachments[0]
	if strings.TrimSpace(att.ContentURL) == "" && strings.TrimSpace(att.Name) == "" {
		return teamsAttachment{}, false
	}
	return teamsAttachment{ContentType: att.ContentType, ContentURL: att.ContentURL, Name: att.Name}, true
}

func (b *teamsBot) SendFileAttachment(ctx context.Context, text string, attachment teamsAttachment) (channels.DeliveryReceipt, error) {
	if strings.TrimSpace(attachment.ContentURL) == "" {
		receipt := channels.DeliveryReceipt{ChannelID: b.channelID, Provider: "msteams", Attempts: 1}
		err := fmt.Errorf("msteams attachment: content URL is required")
		receipt.Status = channels.DeliveryFailed
		receipt.Error = err.Error()
		return receipt, err
	}
	return b.SendAttachment(ctx, text, attachment.ContentURL, attachment.ContentType, attachment.Name)
}

// SendMedia sends staged inline images or requests consent for file uploads.
func (b *teamsBot) SendMedia(ctx context.Context, payload sdk.DirectTextMediaPayload) error {
	const maxImageBytes = 1 << 20
	if err := channelmedia.Validate(payload.Media, channels.MediaLimits{}); err != nil {
		return err
	}
	b.activityMu.Lock()
	last, serviceURL := b.lastActivity, b.serviceURL
	b.activityMu.Unlock()
	if last == nil || serviceURL == "" {
		return fmt.Errorf("msteams: no conversation context")
	}
	var conv struct {
		ID   string `json:"id"`
		Type string `json:"conversationType"`
	}
	if err := json.Unmarshal(last.Conversation, &conv); err != nil || conv.ID == "" {
		return fmt.Errorf("msteams: no conversation ID")
	}
	if to := strings.TrimSpace(payload.To); to != "" && to != last.From.ID && to != conv.ID {
		return fmt.Errorf("msteams: recipient does not match the active conversation")
	}
	body := map[string]any{"type": "message", "text": payload.Text, "textFormat": "plain"}
	if payload.ReplyToID != "" {
		body["replyToId"] = payload.ReplyToID
	}
	attachments := make([]map[string]any, 0, len(payload.Media))
	files := make(map[string]pendingFile)
	remaining := int64(channels.DefaultMaxMediaBytes)
	for _, item := range payload.Media {
		if remaining <= 0 {
			return fmt.Errorf("msteams: media exceeds total byte limit")
		}
		data, name, _, err := channelmedia.ReadLocalFile(item, remaining)
		if err != nil {
			return err
		}
		remaining -= int64(len(data))
		mime := http.DetectContentType(data)
		if len(data) <= maxImageBytes && (mime == "image/png" || mime == "image/jpeg" || mime == "image/gif") {
			config, _, err := image.DecodeConfig(bytes.NewReader(data))
			if err == nil && config.Width >= 1 && config.Height >= 1 && config.Width <= 1024 && config.Height <= 1024 {
				attachments = append(attachments, map[string]any{"name": name, "contentType": mime, "contentUrl": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)})
				continue
			}
		}
		if conv.Type != "personal" || last.From.ID == "" || last.Recipient.ID == "" {
			return fmt.Errorf("msteams: file consent requires a personal conversation")
		}
		if len(data) == 0 {
			return fmt.Errorf("msteams: cannot upload an empty file")
		}
		id := rand.Text()
		files[id] = pendingFile{data: data, name: name, conversation: conv.ID, sender: last.From.ID, bot: last.Recipient.ID, serviceURL: serviceURL}
		consent := map[string]string{"id": id}
		attachments = append(attachments, map[string]any{"name": name, "contentType": fileConsentCard,
			"content": map[string]any{"sizeInBytes": len(data), "acceptContext": consent, "declineContext": consent}})
	}
	if len(attachments) > 0 {
		body["attachments"] = attachments
	}
	if len(files) > 0 {
		if err := b.reserveFiles(files); err != nil {
			return err
		}
	}
	if err := b.postActivity(ctx, serviceURL, conv.ID, last.Recipient.ID, body); err != nil {
		b.fileMu.Lock()
		for id := range files {
			delete(b.pendingFiles, id)
		}
		b.fileMu.Unlock()
		return err
	}
	return nil
}
