package msteams

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func botAttachmentHost(ref string) string {
	u, err := url.Parse(ref)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return ""
	}
	// The Bot Framework credential is not valid for arbitrary Teams links,
	// HTML src attributes, or SharePoint/OneDrive download URLs.
	host := strings.ToLower(u.Hostname())
	path := strings.Split(strings.Trim(u.Path, "/"), "/")
	if !(host == "smba.trafficmanager.net" || strings.HasSuffix(host, ".botframework.com")) ||
		len(path) < 5 || path[len(path)-5] != "v3" || path[len(path)-4] != "attachments" ||
		path[len(path)-3] == "" || path[len(path)-2] != "views" || path[len(path)-1] != "original" {
		return ""
	}
	return host
}

func (b *teamsBot) downloadInlineImage(ctx context.Context, att teamsAttachment) (sdk.InboundAttachment, error) {
	if botAttachmentHost(att.ContentURL) == "" {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: unsupported inline image endpoint")
	}
	blob, err := b.downloadFile(ctx, att.ContentURL, att.Name)
	if err == nil && !strings.HasPrefix(blob.MIME, "image/") {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: attachment is not an image")
	}
	return blob, err
}

func (b *teamsBot) downloadFile(ctx context.Context, ref, name string) (sdk.InboundAttachment, error) {
	host := botAttachmentHost(ref)
	var headers map[string]string
	if host != "" {
		token, err := b.acquireToken(ctx)
		if err != nil {
			return sdk.InboundAttachment{}, err
		}
		headers = map[string]string{"Authorization": "Bearer " + token}
	} else if host = storageHost(ref); host == "" {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: unsupported attachment endpoint")
	}
	blob, err := b.fetchInboundMedia(ctx, ref, headers, channels.SafeHTTPOptions{
		AllowedHosts: []string{host}, MaxBytes: channels.DefaultMaxMediaBytes,
	})
	if err != nil {
		return sdk.InboundAttachment{}, fmt.Errorf("teams: attachment download failed")
	}
	return sdk.InboundAttachment{Name: name, MIME: blob.MIME, Data: blob.Data}, nil
}

func storageHost(ref string) string {
	u, err := url.Parse(ref)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasSuffix(host, ".sharepoint.com") || host == "onedrive.live.com" || host == "api.onedrive.com" {
		return host
	}
	return ""
}

func (b *teamsBot) fetchInboundMedia(ctx context.Context, ref string, headers map[string]string, opts channels.SafeHTTPOptions) (channels.MediaBlob, error) {
	if b.mediaFetch != nil {
		return b.mediaFetch(ctx, ref, headers, opts)
	}
	return channels.FetchSafe(ctx, ref, headers, opts)
}
