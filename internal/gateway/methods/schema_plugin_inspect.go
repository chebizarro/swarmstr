package methods

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const MethodPluginsInspect = "plugins.inspect"

var pluginCatalogIdentity = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)

type PluginInspectRequest struct {
	PluginID      string
	RemotePackage string
	Version       string
}

func DecodePluginInspect(raw json.RawMessage) (PluginInspectRequest, error) {
	var req PluginInspectRequest
	var w struct {
		PluginID    *string `json:"pluginId"`
		CatalogID   *string `json:"catalogId"`
		Source      *string `json:"source"`
		PackageName *string `json:"packageName"`
		Version     *string `json:"version"`
	}
	if err := decodeClosedObject(MethodPluginsInspect, raw, &w); err != nil {
		return req, err
	}
	invalid := fmt.Errorf("invalid plugins.inspect selector")
	if w.Version != nil {
		if strings.TrimSpace(*w.Version) == "" {
			return req, invalid
		}
		req.Version = *w.Version
	}
	switch {
	case w.PluginID != nil && w.CatalogID == nil && w.Source == nil && w.PackageName == nil && w.Version == nil:
		if strings.TrimSpace(*w.PluginID) == "" {
			return req, invalid
		}
		req.PluginID = *w.PluginID
	case w.PluginID == nil && w.CatalogID == nil && w.Source != nil && *w.Source == "clawhub" && w.PackageName != nil:
		if strings.TrimSpace(*w.PackageName) == "" {
			return req, invalid
		}
		req.RemotePackage = *w.PackageName
	case w.PluginID == nil && w.CatalogID != nil && w.Source == nil && w.PackageName == nil:
		if !pluginCatalogIdentity.MatchString(*w.CatalogID) {
			return req, invalid
		}
		prefix, encoded, ok := strings.Cut(*w.CatalogID, "_")
		if !ok || (prefix != "local" && prefix != "ch") {
			return req, invalid
		}
		id, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil || !utf8.Valid(id) || strings.TrimSpace(string(id)) == "" || base64.RawURLEncoding.EncodeToString(id) != encoded {
			return req, invalid
		}
		if prefix == "local" {
			if w.Version != nil {
				return req, fmt.Errorf("invalid request: local plugin inspection does not select releases")
			}
			req.PluginID = string(id)
		} else {
			req.RemotePackage = string(id)
		}
	default:
		return req, invalid
	}
	return req, nil
}
