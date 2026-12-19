package msteams

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func (b *teamsBot) downloadInlineImage(ctx context.Context, att teamsAttachment) (sdk.InboundAttachment, error) {
	u, err := url.Parse(att.ContentURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: invalid attachment URL")
	}
	// The Bot Framework credential is not valid for arbitrary Teams links,
	// HTML src attributes, or SharePoint/OneDrive download URLs.
	host := strings.ToLower(u.Hostname())
	path := strings.Split(strings.Trim(u.Path, "/"), "/")
	if !(host == "smba.trafficmanager.net" || strings.HasSuffix(host, ".botframework.com")) ||
		len(path) < 5 || path[len(path)-5] != "v3" || path[len(path)-4] != "attachments" ||
		path[len(path)-3] == "" || path[len(path)-2] != "views" || path[len(path)-1] != "original" {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: unsupported attachment endpoint")
	}
	token, err := b.acquireToken(ctx)
	if err != nil {
		return sdk.InboundAttachment{}, err
	}
	blob, err := b.fetchInboundMedia(ctx, att.ContentURL, map[string]string{"Authorization": "Bearer " + token}, channels.SafeHTTPOptions{
		AllowedHosts: []string{host}, MaxBytes: channels.DefaultMaxMediaBytes,
	})
	if err != nil {
		return sdk.InboundAttachment{}, err
	}
	if !strings.HasPrefix(blob.MIME, "image/") {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: attachment is not an image")
	}
	return sdk.InboundAttachment{Name: att.Name, MIME: blob.MIME, Data: blob.Data}, nil
}

func (b *teamsBot) fetchInboundMedia(ctx context.Context, ref string, headers map[string]string, opts channels.SafeHTTPOptions) (channels.MediaBlob, error) {
	if b.mediaFetch != nil {
		return b.mediaFetch(ctx, ref, headers, opts)
	}
	return channels.FetchSafe(ctx, ref, headers, opts)
}
