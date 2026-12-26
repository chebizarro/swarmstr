package memory

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const durableGraphFilename = ".metiq-graph.md"

func durableMapping(front []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(front, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("durable frontmatter must be a mapping")
	}
	var check func(*yaml.Node) error
	check = func(n *yaml.Node) error {
		if n.Kind == yaml.AliasNode || n.Anchor != "" {
			return fmt.Errorf("aliases and anchors are not supported in durable frontmatter")
		}
		if n.Kind == yaml.MappingNode {
			seen := map[string]bool{}
			for i := 0; i < len(n.Content); i += 2 {
				k := n.Content[i]
				if k.Kind != yaml.ScalarNode || k.Tag != "!!str" || seen[k.Value] {
					return fmt.Errorf("invalid or duplicate durable key %q", k.Value)
				}
				seen[k.Value] = true
			}
		}
		for _, child := range n.Content {
			if err := check(child); err != nil {
				return err
			}
		}
		return nil
	}
	return doc.Content[0], check(doc.Content[0])
}

func renderDurableTopic(path string, fm durableMemoryFrontmatter, body string) ([]byte, error) {
	var replacement yaml.Node
	if err := replacement.Encode(fm); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular durable topic: %s", path)
	}
	old, err := readLimitedMemoryFile(path)
	switch {
	case err == nil:
		front, _, err := parseMemoryFrontmatter(old)
		if err != nil {
			return nil, err
		}
		existing, err := durableMapping(front)
		if err != nil {
			return nil, err
		}
		owned := map[string]*yaml.Node{}
		typ := reflect.TypeOf(fm)
		for i := range typ.NumField() {
			key, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
			owned[key] = nil
		}
		for i := 0; i < len(replacement.Content); i += 2 {
			owned[replacement.Content[i].Value] = replacement.Content[i+1]
		}
		fields := make([]*yaml.Node, 0, len(existing.Content))
		unknown := map[*yaml.Node]string{}
		lines := strings.Split(string(front), "\n")
		block := existing.Style&yaml.FlowStyle == 0
		for i := 0; i < len(existing.Content); i += 2 {
			k, v := existing.Content[i], existing.Content[i+1]
			if k.Value == "id" && v.Value != fm.ID {
				return nil, fmt.Errorf("durable topic path belongs to a different version")
			}
			if k.Value == "record_format" && v.Value == "2" && fm.RecordFormat != 2 {
				return nil, fmt.Errorf("legacy writer cannot replace a format-2 topic")
			}
			if n, ok := owned[k.Value]; ok {
				if n != nil {
					fields = append(fields, k, n)
				}
				delete(owned, k.Value)
			} else {
				fields = append(fields, k, v)
				if block && k.Column == 1 {
					end := len(lines)
					if i+2 < len(existing.Content) {
						end = existing.Content[i+2].Line - 1
					}
					unknown[k] = strings.Join(lines[k.Line-1:end], "\n") + "\n"
				}
			}
		}
		for i := 0; i < len(replacement.Content); i += 2 {
			k := replacement.Content[i]
			if v := owned[k.Value]; v != nil {
				fields = append(fields, k, v)
			}
		}
		if block && len(unknown) != 0 {
			var output strings.Builder
			for i := 0; i < len(fields); i += 2 {
				if raw, ok := unknown[fields[i]]; ok {
					output.WriteString(raw)
					continue
				}
				encoded, err := yaml.Marshal(&yaml.Node{Kind: yaml.MappingNode, Content: fields[i : i+2]})
				if err != nil {
					return nil, err
				}
				output.Write(encoded)
			}
			return durableTopicBytes(output.String(), body), nil
		}
		existing.Content = fields
		replacement = *existing
	case !os.IsNotExist(err):
		return nil, err
	}
	front, err := yaml.Marshal(&replacement)
	if err != nil {
		return nil, err
	}
	return durableTopicBytes(string(front), body), nil
}

func durableTopicBytes(front, body string) []byte {
	return []byte("---\n" + front + "---\n\n" + strings.TrimSpace(body) + "\n")
}

func graphTopicPath(root string, r MemoryRecord) string {
	return filepath.Join(root, durableCategory(r.Type), hex.EncodeToString([]byte(r.ID))+".md")
}

type durableRecordFields struct {
	AgentID          string         `json:"agent_id,omitempty"`
	Keywords         []string       `json:"keywords,omitempty"`
	Source           MemorySource   `json:"source"`
	EmbeddingModel   string         `json:"embedding_model,omitempty"`
	EmbeddingVersion string         `json:"embedding_version,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

func portableRecordMetadata(m map[string]any) map[string]any {
	md := map[string]any{}
	for _, k := range []string{"durable", "approved", "review_status", "status", "transient", "raw_episode", "chatter", "reflection_source_ids", "promotion_source_ids"} {
		if v, ok := m[k]; ok {
			md[k] = v
		}
	}
	return md
}

func graphTopic(r MemoryRecord, l MemoryLineage) (durableMemoryFrontmatter, error) {
	stamp := func(p *time.Time) string {
		if p == nil || p.IsZero() {
			return ""
		}
		return p.UTC().Format(time.RFC3339Nano)
	}
	source := r.Source
	if source.FilePath != "" && source.Ref == filepath.ToSlash(source.FilePath) {
		source.Ref = ""
	}
	source.FilePath = ""
	raw, err := json.Marshal(durableRecordFields{AgentID: r.AgentID, Keywords: r.Keywords, Source: source, EmbeddingModel: r.EmbeddingModel, EmbeddingVersion: r.EmbeddingVersion, Metadata: portableRecordMetadata(r.Metadata)})
	if err != nil {
		return durableMemoryFrontmatter{}, err
	}
	var extra map[string]any
	if err = json.Unmarshal(raw, &extra); err != nil {
		return durableMemoryFrontmatter{}, err
	}
	return durableMemoryFrontmatter{RecordFormat: 2, LineageID: r.LineageID, PartitionKey: r.PartitionKey, ID: r.ID, Type: r.Type, Scope: r.Scope, Subject: r.Subject, Summary: r.Summary,
		CreatedAt: stamp(&r.CreatedAt), UpdatedAt: stamp(&r.UpdatedAt), ValidFrom: stamp(&r.ValidFrom), ValidUntil: stamp(r.ValidUntil), DeletedAt: stamp(r.DeletedAt),
		Supersedes: append([]string(nil), r.Supersedes...), SupersededBy: r.SupersededBy, Confidence: r.Confidence, Salience: r.Salience, Tags: append([]string(nil), r.Tags...), Pinned: l.Pinned, OriginClass: string(r.OriginClass),
		SessionKind: string(r.SessionKind), SourceSessionID: r.Source.SessionID, ExternalToolTaint: r.Taint.ExternalTool, NetworkTaint: r.Taint.Network, RecalledContent: r.RecalledContent, RecordFields: extra}, nil
}

func decodeGraphTopic(f durableMemoryFrontmatter, body []byte) (MemoryRecord, error) {
	var x durableRecordFields
	raw, err := json.Marshal(f.RecordFields)
	if err != nil {
		return MemoryRecord{}, err
	}
	if err := json.Unmarshal(raw, &x); err != nil {
		return MemoryRecord{}, err
	}
	if f.ID == "" || f.PartitionKey == "" || f.LineageID == "" || (x.Source.SessionID != "" && x.Source.SessionID != f.SourceSessionID) {
		return MemoryRecord{}, fmt.Errorf("invalid format-2 record identity")
	}
	x.Source.SessionID = f.SourceSessionID
	x.Source.FilePath = ""
	var invalid bool
	stamp := func(s string) *time.Time {
		if s == "" {
			return nil
		}
		t := parseMemoryTime(s)
		if t.IsZero() {
			invalid = true
		}
		return &t
	}
	created, updated, from := stamp(f.CreatedAt), stamp(f.UpdatedAt), stamp(f.ValidFrom)
	until, deleted := stamp(f.ValidUntil), stamp(f.DeletedAt)
	if invalid || created == nil || updated == nil || from == nil {
		return MemoryRecord{}, fmt.Errorf("invalid format-2 record time")
	}
	return MemoryRecord{ID: f.ID, LineageID: f.LineageID, AgentID: x.AgentID, PartitionKey: f.PartitionKey, Text: strings.TrimSpace(string(body)), Type: f.Type, Scope: f.Scope, Subject: f.Subject, Summary: f.Summary,
		Keywords: x.Keywords, Tags: f.Tags, Confidence: f.Confidence, Salience: f.Salience, Source: x.Source, OriginClass: MemoryOriginClass(f.OriginClass), SessionKind: MemorySessionKind(f.SessionKind),
		Taint: MemoryTaint{ExternalTool: f.ExternalToolTaint, Network: f.NetworkTaint}, RecalledContent: f.RecalledContent, CreatedAt: *created, UpdatedAt: *updated, ValidFrom: *from, ValidUntil: until, DeletedAt: deleted,
		Pinned: f.Pinned, Supersedes: f.Supersedes, SupersededBy: f.SupersededBy, EmbeddingModel: x.EmbeddingModel, EmbeddingVersion: x.EmbeddingVersion, Metadata: portableRecordMetadata(x.Metadata)}, nil
}
