package whatsappweb

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

type inboundMediaFetch func(context.Context, string, map[string]string, channels.SafeHTTPOptions) (channels.MediaBlob, error)

type bridgeMedia struct {
	DirectPath string `json:"direct_path"`
	Key        []byte `json:"key"`
	Type       string `json:"type"`
	Name       string `json:"name"`
}

// The authenticated bridge event supplies the message's media descriptor.
// The daemon, not the sidecar, fetches the ciphertext.
func (m bridgeMedia) load(ctx context.Context, fetch inboundMediaFetch) (sdk.InboundAttachment, error) {
	const host = "mmg.whatsapp.net"
	const max = 1 << 20
	info := map[string]string{"image": "Image", "sticker": "Image", "audio": "Audio", "video": "Video", "document": "Document"}[m.Type]
	u, err := url.Parse(m.DirectPath)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Fragment != "" ||
		!strings.HasPrefix(u.Path, "/v/") || strings.Contains(u.Path, "\\") || len(m.Key) != 32 || info == "" {
		return sdk.InboundAttachment{}, fmt.Errorf("whatsappweb: invalid media descriptor")
	}
	u.Scheme, u.Host = "https", host
	if fetch == nil {
		fetch = channels.FetchSafe
	}
	blob, err := fetch(ctx, u.String(), nil, channels.SafeHTTPOptions{AllowedHosts: []string{host}, MaxBytes: max + aes.BlockSize + 10})
	if err != nil {
		return sdk.InboundAttachment{}, err
	}
	data, err := openBridgeMedia(blob.Data, m.Key, "WhatsApp "+info+" Keys")
	if err != nil {
		return sdk.InboundAttachment{}, err
	}
	if len(data) == 0 || len(data) > max {
		return sdk.InboundAttachment{}, fmt.Errorf("whatsappweb: invalid media size")
	}
	return sdk.InboundAttachment{Name: m.Name, MIME: http.DetectContentType(data), Data: data}, nil
}

func openBridgeMedia(wire, key []byte, info string) ([]byte, error) {
	const tagSize = 10
	n := len(wire) - tagSize
	invalid := fmt.Errorf("whatsappweb: invalid encrypted attachment")
	if n < aes.BlockSize || n%aes.BlockSize != 0 {
		return nil, invalid
	}
	keys, err := hkdf.Key(sha256.New, key, nil, info, 80)
	if err != nil {
		return nil, err
	}
	iv := keys[:16]
	mac := hmac.New(sha256.New, keys[48:80])
	mac.Write(iv)
	mac.Write(wire[:n])
	if !hmac.Equal(mac.Sum(nil)[:tagSize], wire[n:]) {
		return nil, invalid
	}
	block, err := aes.NewCipher(keys[16:48])
	if err != nil {
		return nil, err
	}
	data := make([]byte, n)
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(data, wire[:n])
	padding := int(data[n-1])
	if padding == 0 || padding > aes.BlockSize {
		return nil, invalid
	}
	for _, b := range data[n-padding:] {
		if int(b) != padding {
			return nil, invalid
		}
	}
	return data[:n-padding], nil
}
