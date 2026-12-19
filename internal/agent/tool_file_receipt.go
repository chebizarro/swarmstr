package agent

import (
	"context"
	"path/filepath"
	"sync"
)

// ToolFileReceipt is captured by native filesystem tools after a successful
// operation. It is not inferred from model arguments or tool output.
type ToolFileReceipt struct {
	Root string `json:"root"`
	Name string `json:"name"`
}

type toolFileReceiptKey struct{}
type toolFileCapture struct {
	mu      sync.Mutex
	receipt *ToolFileReceipt
}

func RecordToolFileReceipt(ctx context.Context, root, name string) {
	capture, _ := ctx.Value(toolFileReceiptKey{}).(*toolFileCapture)
	if capture == nil || !filepath.IsAbs(root) || !filepath.IsAbs(name) {
		return
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return
	}
	canonicalName, err := filepath.EvalSymlinks(name)
	if err != nil {
		return
	}
	rel, err := filepath.Rel(canonicalRoot, canonicalName)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.receipt = &ToolFileReceipt{Root: canonicalRoot, Name: filepath.ToSlash(rel)}
}
