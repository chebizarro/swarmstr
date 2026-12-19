package artifacts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const SessionFileGrantPrefix = "/__metiq__/session-files/"

type SessionFileGrantBinding struct{ Connection, Session, Agent, Path, Message string }
type SessionFileContent struct {
	Data             []byte
	Mime, Attachment string
}
type sessionFileGrant struct {
	binding SessionFileGrantBinding
	expires time.Time
	preview bool
	read    func(context.Context) (SessionFileContent, error)
}

type SessionFileGrants struct {
	mu     sync.Mutex
	grants map[string]sessionFileGrant
}

func (s *SessionFileGrants) Issue(binding SessionFileGrantBinding, preview bool, read func(context.Context) (SessionFileContent, error)) (id, url, expiry string, err error) {
	var bytes [32]byte
	if _, err = rand.Read(bytes[:]); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	total := 0
	for id, g := range s.grants {
		if !now.Before(g.expires) {
			delete(s.grants, id)
		} else if g.binding.Connection == binding.Connection {
			total++
		}
	}
	if total >= 8 || len(s.grants) >= 64 {
		err = fmt.Errorf("session file transport capacity reached")
		return
	}
	if s.grants == nil {
		s.grants = make(map[string]sessionFileGrant)
	}
	id = hex.EncodeToString(bytes[:])
	exp := now.Add(2 * time.Minute)
	s.grants[id] = sessionFileGrant{binding: binding, expires: exp, preview: preview, read: read}
	return id, SessionFileGrantPrefix + id, exp.UTC().Format(time.RFC3339), nil
}

func (s *SessionFileGrants) ReleasePreview(binding SessionFileGrantBinding, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[id]
	if !ok || !g.preview || g.binding != binding {
		return false
	}
	delete(s.grants, id)
	return time.Now().Before(g.expires)
}

func (s *SessionFileGrants) Drop(connection string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, g := range s.grants {
		if g.binding.Connection == connection {
			delete(s.grants, id)
		}
	}
}

func (s *SessionFileGrants) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'")
	id, ok := strings.CutPrefix(r.URL.Path, SessionFileGrantPrefix)
	if !ok || len(id) != 64 || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	g, ok := s.grants[id]
	if ok && !time.Now().Before(g.expires) {
		delete(s.grants, id)
		ok = false
	}
	if ok && !g.preview {
		delete(s.grants, id)
	} // one redemption per download
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	payload, err := g.read(r.Context())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if g.preview {
		s.mu.Lock()
		_, live := s.grants[id]
		s.mu.Unlock()
		if !live || !time.Now().Before(g.expires) {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", payload.Mime)
	if payload.Attachment != "" {
		w.Header().Set("Content-Disposition", payload.Attachment)
	}
	_, _ = w.Write(payload.Data)
}
