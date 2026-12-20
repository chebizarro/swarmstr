package transcripts

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type DirectoryProvider struct{ Dir string }

func (p DirectoryProvider) Info() ProviderInfo {
	return ProviderInfo{ID: "manual-transcript", Name: "Manual Transcript Import", Availability: "enabled", SourceKinds: []string{providerKind}, CanImport: true}
}

var speakerLine = regexp.MustCompile(`^([^:]{1,80}):[\s\p{Zs}]+(.+)$`)

func (p DirectoryProvider) Import(ctx context.Context, save func(Meeting) error) error {
	if !filepath.IsAbs(p.Dir) {
		return fmt.Errorf("transcript import directory must be absolute")
	}
	entries, err := os.ReadDir(p.Dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		var in struct {
			Meeting
			Text string `json:"text"`
		}
		if err := readJSON(filepath.Join(p.Dir, entry.Name()), &in); err != nil {
			return fmt.Errorf("transcript import %q: %w", entry.Name(), err)
		}
		if in.Utterances != nil {
			return fmt.Errorf("transcript import %q: supply text, not utterances", entry.Name())
		}
		for line := range strings.SplitSeq(in.Text, "\n") {
			text := strings.TrimSpace(line)
			if text == "" {
				continue
			}
			speaker := "Speaker"
			if m := speakerLine.FindStringSubmatch(text); m != nil {
				speaker, text = strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
			}
			n := len(in.Utterances) + 1
			if n > 20000 || len(text) > 128<<10 {
				return fmt.Errorf("transcript import %q: too many utterances or utterance too large", entry.Name())
			}
			in.Utterances = append(in.Utterances, Utterance{Sequence: n, ID: fmt.Sprintf("%s-%d", in.ID, n), Speaker: speaker, Text: text, Final: true})
		}
		if err := save(in.Meeting); err != nil {
			return fmt.Errorf("transcript import %q: %w", entry.Name(), err)
		}
	}
	return nil
}
