package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	GraphEvalBaselineSchemaVersion = 1
	GraphEvalDatasetVersion        = "graph-fixtures-v1"
)

// GraphEvalBaseline is separate from MemoryEvalBaseline: no graph fields or
// fixture changes can change the ordinary schema, dataset, or dated files.
type GraphEvalBaseline struct {
	SchemaVersion  int          `json:"schema_version"`
	DatasetVersion string       `json:"dataset_version"`
	RecordedAt     string       `json:"recorded_at"`
	Run            GraphEvalRun `json:"run"`
}

func NewGraphEvalBaseline(run GraphEvalRun, now time.Time) GraphEvalBaseline {
	return GraphEvalBaseline{GraphEvalBaselineSchemaVersion, GraphEvalDatasetVersion, now.UTC().Format(time.RFC3339), run}
}

func GraphEvalBaselineDir(home string) string {
	return filepath.Join(strings.TrimSpace(home), ".metiq", "memory-evals", "graph-baselines")
}

func SaveGraphEvalBaseline(dir string, baseline GraphEvalBaseline) (string, error) {
	payload, err := json.MarshalIndent(baseline, "", "  ")
	if err != nil {
		return "", err
	}
	now, err := time.Parse(time.RFC3339, baseline.RecordedAt)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, now.UTC().Format("2006-01-02")+".json")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		return "", err
	}
	return path, nil
}
