// Package transcripts owns completed meeting snapshots, independently of chat.
package transcripts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxSnapshot  = 4 << 20
	providerKind = "posthoc-transcript"
)

var validID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

type Provider interface {
	Info() ProviderInfo
	Import(context.Context, func(Meeting) error) error
}

type ProviderInfo struct {
	ID           string   `json:"providerId"`
	Name         string   `json:"name"`
	Availability string   `json:"availability"`
	SourceKinds  []string `json:"sourceKinds"`
	CanImport    bool     `json:"canImport"`
}

type Meeting struct {
	ID         string      `json:"meetingId"`
	Started    time.Time   `json:"startedAt"`
	Title      string      `json:"title,omitempty"`
	Account    string      `json:"accountId,omitempty"`
	Agent      string      `json:"agentId,omitempty"`
	Summary    *Summary    `json:"summary,omitempty"`
	Utterances []Utterance `json:"utterances"`
}

type Summary struct {
	GeneratedAt    string   `json:"generatedAt"`
	Overview       string   `json:"overview"`
	Decisions      []string `json:"decisions"`
	ActionItems    []string `json:"actionItems"`
	Risks          []string `json:"risks"`
	Participants   []string `json:"participants"`
	Source         string   `json:"source,omitempty"`
	Model          string   `json:"model,omitempty"`
	Markdown       string   `json:"markdown"`
	UtteranceCount int      `json:"utteranceCount"`
}

type Utterance struct {
	Sequence int    `json:"sequence"`
	ID       string `json:"id"`
	Speaker  string `json:"speakerLabel"`
	Text     string `json:"text"`
	Final    bool   `json:"final"`
}

type snapshot struct {
	Provider ProviderInfo `json:"provider"`
	Meeting
}

func (s snapshot) selector() string {
	return s.Provider.ID + "/" + s.ID + "/" + s.Started.UTC().Format(time.RFC3339Nano)
}

func archiveName(selector string) string {
	return fmt.Sprintf("%x.json", sha256.Sum256([]byte(selector)))
}

// Archive is built under the state lock, then published read-only to handlers.
type Archive struct {
	root     string
	provider ProviderInfo
	index    []session
}

func Open(ctx context.Context, stateDir string, provider Provider) (*Archive, error) {
	a := &Archive{root: filepath.Join(stateDir, "meeting-transcripts"), provider: provider.Info()}
	if err := os.MkdirAll(a.root, 0700); err != nil {
		return nil, err
	}
	if err := provider.Import(ctx, func(m Meeting) error {
		s := snapshot{Provider: a.provider, Meeting: m}
		return a.save(s)
	}); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(a.root)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if filepath.Ext(f.Name()) != ".json" {
			continue
		}
		var s snapshot
		if err := readJSON(filepath.Join(a.root, f.Name()), &s); err != nil {
			return nil, fmt.Errorf("read archived meeting %q: %w", f.Name(), err)
		}
		if archiveName(s.selector()) != f.Name() {
			return nil, errors.New("archived meeting selector mismatch")
		}
		a.index = append(a.index, s.session())
	}
	slices.SortFunc(a.index, func(a, b session) int {
		if c := b.Started.Compare(a.Started); c != 0 {
			return c
		}
		return strings.Compare(a.Selector, b.Selector)
	})
	return a, nil
}

func (a *Archive) save(s snapshot) error {
	if !validID.MatchString(s.ID) || !validID.MatchString(s.Provider.ID) || s.Started.IsZero() ||
		!bounded(s.Title, 256) || !bounded(s.Account, 256) || !bounded(s.Agent, 256) || len(s.Utterances) == 0 {
		return errors.New("invalid meeting metadata or empty transcript")
	}
	if notes := s.Summary; notes != nil {
		data, err := json.Marshal(notes)
		if err != nil || len(data) > 128<<10 {
			return errors.New("transcript summary too large")
		}
		if notes.UtteranceCount < 0 || (notes.Source != "" && notes.Source != "model" && notes.Source != "heuristic") {
			return errors.New("invalid transcript summary")
		}
		for _, field := range []*[]string{&notes.Decisions, &notes.ActionItems, &notes.Risks, &notes.Participants} {
			if *field == nil {
				*field = []string{}
			}
		}
	}
	s.Started = s.Started.UTC()
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(data) > maxSnapshot {
		return errors.New("meeting exceeds archive size limit")
	}
	path := filepath.Join(a.root, archiveName(s.selector()))
	var old snapshot
	if err := readJSON(path, &old); err == nil {
		prev, err := json.Marshal(old)
		if err != nil {
			return err
		}
		if bytes.Equal(prev, data) {
			return nil
		}
		return fmt.Errorf("conflicting snapshot for selector %q", s.selector())
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(a.root, ".import-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(a.root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readJSON(path string, out any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSnapshot+1))
	if err != nil {
		return err
	}
	if len(data) > maxSnapshot || !utf8.Valid(data) {
		return errors.New("invalid file size or encoding")
	}
	return decode(data, out)
}

func decode(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func bounded(s string, n int) bool { return utf8.RuneCountInString(s) <= n }
