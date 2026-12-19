package email

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"metiq/internal/plugins/sdk"
)

// The IMAP literal is already bounded to 4 MiB. Bound decoded bytes and
// traversal independently as well, including for nested multipart messages.
func parseMIMEMessage(uid string, raw []byte) imapMessage {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return imapMessage{uid: uid, date: time.Now()}
	}
	out := imapMessage{
		uid: uid, date: time.Now(), from: msg.Header.Get("From"), subject: msg.Header.Get("Subject"),
		messageID: msg.Header.Get("Message-ID"), inReplyTo: msg.Header.Get("In-Reply-To"), references: msg.Header.Get("References"),
	}
	if date, err := msg.Header.Date(); err == nil {
		out.date = date
	}
	remaining, parts := int64(4<<20), 64
	var walk func(func(string) string, io.Reader, int)
	walk = func(header func(string) string, reader io.Reader, depth int) {
		if depth > 8 || parts == 0 || remaining == 0 {
			return
		}
		parts--
		contentType, params, _ := mime.ParseMediaType(header("Content-Type"))
		disposition, dispParams, _ := mime.ParseMediaType(header("Content-Disposition"))
		switch strings.ToLower(strings.TrimSpace(header("Content-Transfer-Encoding"))) {
		case "base64":
			reader = base64.NewDecoder(base64.StdEncoding, reader)
		case "quoted-printable":
			reader = quotedprintable.NewReader(reader)
		}
		if strings.HasPrefix(contentType, "multipart/") && params["boundary"] != "" {
			mr := multipart.NewReader(reader, params["boundary"])
			for parts > 0 && remaining > 0 {
				part, err := mr.NextRawPart()
				if err != nil {
					break
				}
				walk(part.Header.Get, part, depth+1)
				_ = part.Close()
			}
			return
		}
		data, err := io.ReadAll(io.LimitReader(reader, remaining+1))
		if err != nil || int64(len(data)) > remaining {
			return
		}
		remaining -= int64(len(data))
		name := firstNonEmpty(dispParams["filename"], params["name"])
		if len(data) > 0 && (name != "" || disposition == "attachment" || strings.HasPrefix(contentType, "image/") || strings.HasPrefix(contentType, "audio/") || strings.HasPrefix(contentType, "video/")) {
			if len(out.attachments) < 8 {
				out.attachments = append(out.attachments, sdk.InboundAttachment{Name: name, MIME: http.DetectContentType(data), Data: data})
			}
			return
		}
		if (contentType == "" || contentType == "text/plain") && out.body == "" {
			out.body = strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n"))
		}
	}
	walk(msg.Header.Get, msg.Body, 0)
	return out
}
