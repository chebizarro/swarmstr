package methods

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	MethodSessionsFilesStat           = "sessions.files.stat"
	MethodSessionsFilesDownload       = "sessions.files.download"
	MethodSessionsFilesAssets         = "sessions.files.assets"
	MethodSessionsFilesPreview        = "sessions.files.preview"
	MethodSessionsFilesPreviewRelease = "sessions.files.preview.release"
)

type SessionFileRef struct {
	Path           string  `json:"path"`
	MessageEntryID *string `json:"messageEntryId"`
}

type SessionFileReadRequest struct {
	SessionFileRef
	SessionKey   string           `json:"sessionKey"`
	AgentID      *string          `json:"agentId"`
	Files        []SessionFileRef `json:"-"`
	Refs         []string         `json:"refs"`
	HTML         *string          `json:"html"`
	AllowScripts *bool            `json:"allowScripts"`
	PreviewID    *string          `json:"previewId"`
}

func DecodeSessionFileRead(method string, raw json.RawMessage) (SessionFileReadRequest, error) {
	var req SessionFileReadRequest
	invalid := fmt.Errorf("invalid %s params", method)
	validPath := func(p string) bool { return strings.TrimSpace(p) != "" && len([]rune(p)) <= 4096 }
	validRef := func(f SessionFileRef) bool {
		return validPath(f.Path) && (f.MessageEntryID == nil || strings.TrimSpace(*f.MessageEntryID) != "")
	}
	if method == MethodSessionsFilesStat {
		var w struct {
			SessionKey string            `json:"sessionKey"`
			AgentID    *string           `json:"agentId"`
			Files      []json.RawMessage `json:"files"`
		}
		if err := decodeClosedObject(method, raw, &w); err != nil {
			return req, err
		}
		if len(w.Files) == 0 || len(w.Files) > 64 {
			return req, invalid
		}
		req.SessionKey, req.AgentID = w.SessionKey, w.AgentID
		for _, raw := range w.Files {
			var f SessionFileRef
			if err := decodeClosedObject(method, raw, &f); err != nil {
				return req, err
			}
			if !validRef(f) {
				return req, invalid
			}
			req.Files = append(req.Files, f)
		}
	} else {
		if err := decodeClosedObject(method, raw, &req); err != nil {
			return req, err
		}
		if !validRef(req.SessionFileRef) {
			return req, invalid
		}
		if (method == MethodSessionsFilesAssets) != (req.Refs != nil) ||
			(method == MethodSessionsFilesPreview) != (req.HTML != nil) ||
			(method == MethodSessionsFilesPreviewRelease) != (req.PreviewID != nil) ||
			(method != MethodSessionsFilesPreview && req.AllowScripts != nil) {
			return req, invalid
		}
		if len(req.Refs) > 64 || (req.HTML != nil && len(*req.HTML) > 2<<20) ||
			(req.PreviewID != nil && (strings.TrimSpace(*req.PreviewID) == "" || len(*req.PreviewID) > 256)) {
			return req, invalid
		}
		for _, r := range req.Refs {
			if !validPath(r) {
				return req, invalid
			}
		}
	}
	if strings.TrimSpace(req.SessionKey) == "" || (req.AgentID != nil && strings.TrimSpace(*req.AgentID) == "") {
		return req, invalid
	}
	return req, nil
}
