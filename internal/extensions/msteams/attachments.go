package msteams

import (
	"bytes"
	"context"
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
	ContentType string
	ContentURL  string
	Name        string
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

// SendMedia sends small staged inline images to the active Teams conversation.
// File-consent cards and external file uploads are separate from inline images.
func (b *teamsBot) SendMedia(ctx context.Context, payload sdk.DirectTextMediaPayload) error {
	const maxImageBytes = 1 << 20
	if err := channelmedia.Validate(payload.Media, channels.MediaLimits{MaxBytes: maxImageBytes}); err != nil {
		return err
	}
	b.activityMu.Lock()
	last, serviceURL := b.lastActivity, b.serviceURL
	b.activityMu.Unlock()
	if last == nil || serviceURL == "" {
		return fmt.Errorf("msteams: no conversation context")
	}
	var conv struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(last.Conversation, &conv); err != nil || conv.ID == "" {
		return fmt.Errorf("msteams: no conversation ID")
	}
	if to := strings.TrimSpace(payload.To); to != "" && to != last.From.ID && to != conv.ID {
		return fmt.Errorf("msteams: recipient does not match the active conversation")
	}
	attachments := make([]map[string]any, 0, len(payload.Media))
	for _, item := range payload.Media {
		data, name, _, err := channelmedia.ReadLocalFile(item, maxImageBytes)
		if err != nil {
			return err
		}
		mime := http.DetectContentType(data)
		switch mime {
		case "image/png", "image/jpeg", "image/gif":
		default:
			return fmt.Errorf("msteams: unsupported inline image MIME %s", mime)
		}
		config, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || config.Width < 1 || config.Height < 1 || config.Width > 1024 || config.Height > 1024 {
			return fmt.Errorf("msteams: inline images must have dimensions between 1 and 1024 pixels")
		}
		attachments = append(attachments, map[string]any{"name": name, "contentType": mime, "contentUrl": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)})
	}
	body := map[string]any{"type": "message", "text": payload.Text, "textFormat": "plain"}
	if len(attachments) > 0 {
		body["attachments"] = attachments
	}
	if payload.ReplyToID != "" {
		body["replyToId"] = payload.ReplyToID
	}
	return b.postActivity(ctx, serviceURL, conv.ID, last.Recipient.ID, body)
}
