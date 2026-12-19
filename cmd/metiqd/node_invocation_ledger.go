package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const nodeLedgerLimit = 16 << 20

// No connection ID is durable: restored runs can never authorize a node RPC.
const restoredNodeRun = "restored"
const interruptedNodeRun = "invocation interrupted; capture outcome unknown"

type durableNodeRun struct {
	nodeInvocationRecord
	Credential string `json:"credential"`
}

func openNodeInvocationRegistry(dir string) (*nodeInvocationRegistry, error) {
	r := newNodeInvocationRegistry()
	r.ledgerPath = filepath.Join(dir, "node-invocations.json")
	f, err := os.Open(r.ledgerPath)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, nodeLedgerLimit+1))
	if err != nil {
		return nil, err
	}
	var runs []durableNodeRun
	if len(b) > nodeLedgerLimit {
		return nil, fmt.Errorf("node ledger too large")
	}
	if err := json.Unmarshal(b, &runs); err != nil {
		return nil, err
	}
	if len(runs) > maxNodeInvocations {
		return nil, fmt.Errorf("node ledger exceeds capacity")
	}
	now := time.Now().UnixMilli()
	for _, row := range runs {
		rec := row.nodeInvocationRecord
		if !validNodeRef(rec.RunID) || !validNodeRef(rec.NodeID) || row.Credential == "" || rec.TimeoutMS <= 0 || rec.TimeoutMS > 300000 {
			return nil, fmt.Errorf("invalid node ledger record")
		}
		if now > rec.CreatedAt+int64(rec.TimeoutMS)+invocationTTL.Milliseconds() {
			continue
		}
		if _, exists := r.runs[rec.RunID]; exists {
			return nil, fmt.Errorf("duplicate node ledger record")
		}
		switch rec.Status {
		case "queued":
			// The previous daemon may already have delivered this reservation.
			rec.Status, rec.Error, rec.UpdatedAt = "error", interruptedNodeRun, now
		case "ok", "error", "cancelled":
		default:
			return nil, fmt.Errorf("invalid node ledger status")
		}
		if rec.Args == nil {
			rec.Args = map[string]any{}
		}
		rec.nativeConnection, rec.nativeCredential = restoredNodeRun, row.Credential
		r.runs[rec.RunID] = rec
		r.order = append(r.order, rec.RunID)
	}
	return r, nil
}

// persistNativeRun commits a reservation or terminal result before it becomes
// visible to a peer. Caller holds mu; the in-memory record changes only on success.
func (r *nodeInvocationRegistry) persistNativeRun(next nodeInvocationRecord) error {
	if r.ledgerPath == "" {
		return nil
	}
	rows := make([]durableNodeRun, 0, len(r.order)+1)
	for _, id := range r.order {
		rec := r.runs[id]
		if id != next.RunID && rec.nativeConnection != "" {
			rows = append(rows, durableNodeRun{rec, rec.nativeCredential})
		}
	}
	rows = append(rows, durableNodeRun{next, next.nativeCredential})
	b, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if len(b) > nodeLedgerLimit {
		return fmt.Errorf("node ledger byte capacity reached")
	}
	dir := filepath.Dir(r.ledgerPath)
	tmp, err := os.CreateTemp(dir, ".node-invocations-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), r.ledgerPath)
}
