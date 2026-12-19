package msteams

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"metiq/internal/gateway/channels"
)

const (
	fileDownloadInfo = "application/vnd.microsoft.teams.file.download.info"
	fileConsentCard  = "application/vnd.microsoft.teams.card.file.consent"
	fileInfoCard     = "application/vnd.microsoft.teams.card.file.info"
	fileConsentTTL   = 15 * time.Minute
)

type pendingFile struct {
	data                                        []byte
	name, conversation, sender, bot, serviceURL string
	expires                                     time.Time
	claimed                                     bool
}

func (b *teamsBot) reserveFiles(files map[string]pendingFile) error {
	b.fileMu.Lock()
	defer b.fileMu.Unlock()
	select {
	case <-b.done:
		return fmt.Errorf("msteams: channel closed")
	default:
	}
	now := time.Now()
	var total int
	for id, file := range b.pendingFiles {
		if !file.claimed && !now.Before(file.expires) {
			delete(b.pendingFiles, id)
		} else {
			total += len(file.data)
		}
	}
	for _, file := range files {
		total += len(file.data)
	}
	if total > channels.DefaultMaxMediaBytes || len(b.pendingFiles)+len(files) > channels.MaxMediaItems {
		return fmt.Errorf("msteams: pending file consent limit exceeded")
	}
	if b.pendingFiles == nil {
		b.pendingFiles = make(map[string]pendingFile)
	}
	for id, file := range files {
		file.expires = now.Add(fileConsentTTL)
		b.pendingFiles[id] = file
	}
	return nil
}

func (b *teamsBot) handleFileConsent(ctx context.Context, activity botFrameworkActivity) int {
	var value struct {
		Action  string `json:"action"`
		Context struct {
			ID string `json:"id"`
		} `json:"context"`
		UploadInfo struct {
			UploadURL  string `json:"uploadUrl"`
			ContentURL string `json:"contentUrl"`
			UniqueID   string `json:"uniqueId"`
			FileType   string `json:"fileType"`
		} `json:"uploadInfo"`
	}
	var conv struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(activity.Value, &value) != nil || json.Unmarshal(activity.Conversation, &conv) != nil ||
		value.Context.ID == "" || (value.Action != "accept" && value.Action != "decline") {
		return http.StatusBadRequest
	}
	id, info := value.Context.ID, value.UploadInfo
	b.fileMu.Lock()
	file, ok := b.pendingFiles[id]
	if !ok || file.claimed || !time.Now().Before(file.expires) ||
		file.sender != activity.From.ID || file.bot != activity.Recipient.ID || file.conversation != conv.ID {
		b.fileMu.Unlock()
		return http.StatusOK
	}
	if value.Action == "decline" {
		delete(b.pendingFiles, id)
		b.fileMu.Unlock()
		return http.StatusOK
	}
	host := storageHost(info.UploadURL)
	if host == "" || storageHost(info.ContentURL) == "" || info.UniqueID == "" {
		b.fileMu.Unlock()
		return http.StatusBadRequest
	}
	file.claimed = true
	b.pendingFiles[id] = file
	b.fileMu.Unlock()
	defer func() {
		b.fileMu.Lock()
		delete(b.pendingFiles, id)
		b.fileMu.Unlock()
	}()

	if err := b.uploadFile(ctx, info.UploadURL, host, file.data); err != nil {
		return http.StatusBadGateway
	}
	body := map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": fileInfoCard, "contentUrl": info.ContentURL, "name": file.name,
		"content": map[string]string{"uniqueId": info.UniqueID, "fileType": info.FileType},
	}}}
	if err := b.postActivity(ctx, file.serviceURL, file.conversation, file.bot, body); err != nil {
		return http.StatusBadGateway
	}
	return http.StatusOK
}

func (b *teamsBot) uploadFile(ctx context.Context, ref, host string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, ref, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
	do := b.uploadDo
	if do == nil {
		client := channels.NewSSRFClient(channels.SafeHTTPOptions{AllowedHosts: []string{host}})
		defer client.CloseIdleConnections()
		// Never forward file bytes to a redirected upload target.
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		do = client.Do
	}
	resp, err := do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("msteams: file upload status %d", resp.StatusCode)
	}
	return nil
}
