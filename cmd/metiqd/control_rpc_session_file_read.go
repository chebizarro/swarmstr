package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"golang.org/x/net/html"
	"metiq/internal/gateway/artifacts"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

var sessionFileGrants artifacts.SessionFileGrants

type sessionFileReadSource struct {
	root       *os.Root
	canonical  string
	rootInfo   fs.FileInfo
	physicalID string
	transcript map[string]state.TranscriptEntryDoc
}

func (h controlRPCHandler) withSessionFileSource(ctx context.Context, cfg state.ConfigDoc, key, agent string, actor sessioncoord.Actor, historical bool, use func(sessionFileReadSource) error) error {
	return h.deps.sessionCoordinator.WithSessionReadAccess(ctx, key, actor, func() error {
		entry, _, err := resolveSessionWorkspace(ctx, cfg, h.deps.docsRepo, h.deps.sessionStore, key, agent)
		if err != nil || entry.SessionID == "" {
			return state.ErrNotFound
		}
		current, err := h.deps.sessionStore.WithSessionID(key, entry.SessionID, func(e state.SessionEntry) error {
			if agent != "" && defaultAgentID(e.AgentID) != agent {
				return state.ErrNotFound
			}
			rootPath, err := sessionFileService.CanonicalRoot(workspace.ResolveSessionWorkspaceDir(cfg, e))
			if err != nil {
				return err
			}
			root, err := os.OpenRoot(rootPath)
			if err != nil {
				return fmt.Errorf("workspace unavailable")
			}
			defer root.Close()
			info, err := root.Stat(".")
			if err != nil {
				return fmt.Errorf("workspace unavailable")
			}
			source := sessionFileReadSource{root: root, canonical: rootPath, rootInfo: info, physicalID: e.SessionID}
			if historical {
				tx := h.deps.transcriptRepo
				if tx == nil {
					return fmt.Errorf("session file history unavailable")
				}
				var rows []state.TranscriptEntryDoc
				if e.TranscriptGraphVersion > 0 {
					rows, err = tx.ListSessionPath(ctx, e.SessionID, e.ActiveTranscriptLeafID)
				} else {
					rows, err = tx.ListSessionAllBranches(ctx, e.SessionID)
				}
				if err != nil {
					return err
				}
				source.transcript = make(map[string]state.TranscriptEntryDoc, len(rows))
				for _, r := range rows {
					source.transcript[r.EntryID] = r
				}
			}
			return use(source)
		})
		if err == nil && !current {
			return state.ErrNotFound
		}
		return err
	})
}

// A historical selector never falls back to the current contents of a
// coincidentally named file. It must bind an exact native receipt, still in
// the caller's currently authorized workspace.
func (s sessionFileReadSource) name(r methods.SessionFileRef) (string, error) {
	name, err := workspace.SessionFileName(s.canonical, r.Path)
	if err != nil || r.MessageEntryID == nil {
		return name, err
	}
	entry, ok := s.transcript[*r.MessageEntryID]
	if !ok || entry.Role != "system" || entry.FileWorkspaceRoot != s.canonical || entry.FileWorkspaceName != name {
		return "", workspace.ErrUnsafePath
	}
	return name, nil
}

type sessionAsset struct {
	Ref     string  `json:"ref"`
	Mime    string  `json:"mimeType,omitempty"`
	Content *string `json:"content,omitempty"`
	Error   string  `json:"error,omitempty"`
}

func sessionAssetName(document, ref string) (string, error) {
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() || u.Host != "" || u.Path == "" || strings.HasPrefix(u.Path, "/") || strings.Contains(u.Path, "\\") {
		return "", workspace.ErrUnsafePath
	}
	name := path.Join(path.Dir(document), u.Path)
	if name == ".." || name == "." || strings.HasPrefix(name, "../") {
		return "", workspace.ErrUnsafePath
	}
	return name, nil
}

func readSessionAsset(ctx context.Context, s sessionFileReadSource, document, ref string, budget int64) sessionAsset {
	asset := sessionAsset{Ref: ref}
	name, err := sessionAssetName(document, ref)
	if err != nil {
		asset.Error = "outside_session_boundary"
		return asset
	}
	if budget > 1<<20 {
		budget = 1 << 20
	}
	data, err := workspace.ReadSessionFileBytes(ctx, s.root, name, budget)
	if err != nil {
		switch {
		case errors.Is(err, workspace.ErrTooLarge):
			asset.Error = "too_large"
		case errors.Is(err, workspace.ErrUnsafePath), errors.Is(err, workspace.ErrNotRegular):
			asset.Error = "outside_session_boundary"
		default:
			asset.Error = "not_found"
		}
		return asset
	}
	mimeType := http.DetectContentType(data)
	switch ext := strings.ToLower(path.Ext(name)); ext {
	case ".css":
		mimeType = "text/css"
	case ".js", ".mjs":
		mimeType = "text/javascript"
	}
	if mimeType != "text/css" && mimeType != "text/javascript" && !strings.HasPrefix(mimeType, "image/") && !strings.HasPrefix(mimeType, "audio/") && !strings.HasPrefix(mimeType, "video/") {
		asset.Error = "unsupported"
		return asset
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	asset.Mime, asset.Content = mimeType, &encoded
	return asset
}

func previewSessionHTML(ctx context.Context, s sessionFileReadSource, doc, input string) (rendered string, omitted int, ok bool) {
	tree, err := html.Parse(strings.NewReader(input))
	if err != nil {
		return "", 0, false
	}
	budget := int64(1 << 20)
	images := 0
	var visit func(*html.Node, int) bool
	visit = func(n *html.Node, depth int) bool {
		if depth > 128 || ctx.Err() != nil {
			return false
		}
		if n.Type == html.ElementNode {
			if n.Namespace != "" {
				return false
			}
			switch n.Data {
			case "html", "head", "body", "title", "main", "section", "article", "header", "footer", "nav", "div", "span", "p", "h1", "h2", "h3", "h4", "h5", "h6", "br", "hr", "em", "strong", "b", "i", "u", "pre", "code", "ul", "ol", "li", "blockquote", "table", "thead", "tbody", "tr", "th", "td", "figure", "figcaption", "img":
			default:
				return false
			}
			attrs := n.Attr
			n.Attr = nil
			for _, a := range attrs {
				if a.Namespace != "" {
					continue
				}
				if a.Key == "alt" || a.Key == "title" {
					n.Attr = append(n.Attr, a)
				}
				if n.Data != "img" || a.Key != "src" {
					continue
				}
				images++
				if images > 64 {
					omitted++
					continue
				}
				image := readSessionAsset(ctx, s, doc, a.Val, budget)
				switch image.Mime {
				case "image/png", "image/jpeg", "image/gif", "image/webp":
					budget -= int64(base64.StdEncoding.DecodedLen(len(*image.Content)))
					n.Attr = append(n.Attr, html.Attribute{Key: "src", Val: "data:" + image.Mime + ";base64," + *image.Content})
				default:
					omitted++
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if !visit(child, depth+1) {
				return false
			}
		}
		return true
	}
	if !visit(tree, 0) {
		return "", 0, false
	}
	var b bytes.Buffer
	if html.Render(&b, tree) != nil || b.Len() > 2<<20 {
		return "", 0, false
	}
	return b.String(), omitted, true
}

func (h controlRPCHandler) handleSessionFileRead(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	req, err := methods.DecodeSessionFileRead(method, in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	if _, err := authenticatedGatewayOperator(ctx); err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	conn, _ := gatewayws.ConnectionIDFromContext(ctx)
	value := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	agentID := value(req.AgentID)
	binding := artifacts.SessionFileGrantBinding{Connection: conn, Session: req.SessionKey, Agent: agentID, Path: req.Path, Message: value(req.MessageEntryID)}
	var result any
	if method == methods.MethodSessionsFilesPreviewRelease {
		return nostruntime.ControlRPCResult{Result: map[string]any{"released": conn != "" && sessionFileGrants.ReleasePreview(binding, *req.PreviewID)}}, nil
	}
	if (method == methods.MethodSessionsFilesPreview || method == methods.MethodSessionsFilesDownload) && conn == "" {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("invalid request: session file grants require a WebSocket")
	}
	actor := sessionCollabActor(ctx)
	history := req.MessageEntryID != nil
	for _, f := range req.Files {
		history = history || f.MessageEntryID != nil
	}
	err = h.withSessionFileSource(ctx, cfg, req.SessionKey, agentID, actor, history, func(s sessionFileReadSource) error {
		if method == methods.MethodSessionsFilesStat {
			rows := make([]map[string]string, 0, len(req.Files))
			for _, f := range req.Files {
				status := "unknown"
				if name, err := s.name(f); err == nil {
					if _, err := workspace.SessionFileStat(s.root, name); err == nil {
						status = "file"
					} else if errors.Is(err, fs.ErrNotExist) {
						status = "missing"
					}
				}
				rows = append(rows, map[string]string{"path": f.Path, "status": status})
			}
			result = map[string]any{"sessionKey": req.SessionKey, "files": rows}
			return nil
		}
		name, err := s.name(req.SessionFileRef)
		if err != nil {
			return fmt.Errorf("invalid request: file outside session boundary")
		}
		if _, err := workspace.SessionFileStat(s.root, name); err != nil {
			return fmt.Errorf("invalid request: session file not found")
		}
		if method == methods.MethodSessionsFilesAssets {
			assets := make([]sessionAsset, 0, len(req.Refs))
			budget := int64(4 << 20)
			for _, ref := range req.Refs {
				asset := readSessionAsset(ctx, s, name, ref, budget)
				if asset.Content != nil {
					budget -= int64(base64.StdEncoding.DecodedLen(len(*asset.Content)))
				}
				budget = max(0, budget)
				assets = append(assets, asset)
			}
			result = map[string]any{"assets": assets}
			return nil
		}
		var snapshot artifacts.SessionFileContent
		var previewHTML string
		omitted := 0
		preview := method == methods.MethodSessionsFilesPreview
		if preview {
			var ok bool
			previewHTML, omitted, ok = previewSessionHTML(ctx, s, name, *req.HTML)
			if !ok {
				result = map[string]any{"status": "unsupported", "html": *req.HTML, "omitted": 0}
				return nil
			}
			snapshot.Mime = "text/html; charset=utf-8"
		} else {
			data, err := workspace.ReadSessionFileBytes(ctx, s.root, name, 16<<20)
			if err != nil {
				return fmt.Errorf("invalid request: session file cannot be downloaded")
			}
			snapshot.Mime = mime.TypeByExtension(path.Ext(name))
			if snapshot.Mime == "" {
				snapshot.Mime = "application/octet-stream"
			}
			snapshot.Attachment = mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)})
			snapshot.Data = data
		}
		digest := sha256.Sum256(snapshot.Data)
		snapshot.Data = nil
		physicalID, rootPath, rootInfo := s.physicalID, s.canonical, s.rootInfo
		id, href, exp, err := sessionFileGrants.Issue(binding, preview, func(requestCtx context.Context) (artifacts.SessionFileContent, error) {
			if ctx.Err() != nil {
				return artifacts.SessionFileContent{}, state.ErrNotFound
			}
			activeCfg := cfg
			if h.deps.configState != nil {
				activeCfg = h.deps.configState.Get()
			}
			out := snapshot
			err := h.withSessionFileSource(requestCtx, activeCfg, req.SessionKey, agentID, actor, history, func(current sessionFileReadSource) error {
				if ctx.Err() != nil || physicalID != current.physicalID || rootPath != current.canonical || !os.SameFile(rootInfo, current.rootInfo) {
					return state.ErrNotFound
				}
				currentName, err := current.name(req.SessionFileRef)
				if err != nil || name != currentName {
					return state.ErrNotFound
				}
				if preview {
					if _, err := workspace.SessionFileStat(current.root, name); err != nil {
						return err
					}
					out.Data = []byte(previewHTML)
					return nil
				}
				out.Data, err = workspace.ReadSessionFileBytes(requestCtx, current.root, name, 16<<20)
				if err != nil || sha256.Sum256(out.Data) != digest {
					return state.ErrNotFound
				}
				return nil
			})
			return out, err
		})
		if err != nil {
			return err
		}
		if preview {
			result = map[string]any{"status": "ready", "html": previewHTML, "omitted": omitted, "previewId": id, "sandboxPath": href}
		} else {
			result = map[string]any{"filename": path.Base(name), "mimeType": snapshot.Mime, "url": href, "expiresAt": exp}
		}
		return nil
	})
	return nostruntime.ControlRPCResult{Result: result}, err
}
