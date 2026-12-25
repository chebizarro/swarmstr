package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/nostr/relaypool"
	"metiq/internal/policy"
	"metiq/internal/store/state"
)

const (
	configPending  = "pending"
	configAccepted = "accepted"
	configRejected = "rejected"
)

// All access to current and doc is protected by runtimeConfigCommitMu. The
// sidecar is projection-only: losing it cannot roll back a local commit or
// validate an obsolete event ID. The generation is embedded in the config.
type configAuthority struct {
	path    string
	owner   string
	active  bool
	current config.Projection
	doc     state.ConfigDoc
	disk    configDiskStamp
	changed chan struct{}
	write   func(string, state.ConfigDoc, config.Projection) error
}

type configDiskStamp struct {
	hash          [32]byte
	valid, exists bool
}

func readConfigDisk(path string) ([]byte, configDiskStamp, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, configDiskStamp{valid: true}, err
	}
	if err != nil {
		return nil, configDiskStamp{}, err
	}
	return raw, configDiskStamp{hash: sha256.Sum256(raw), valid: true, exists: true}, nil
}

func (a *configAuthority) checkDisk() error {
	_, stamp, _ := readConfigDisk(a.path)
	if !stamp.valid || a.disk != stamp {
		return fmt.Errorf("%w: config file changed on disk; re-read and retry", methods.ErrConfigConflict)
	}
	return nil
}

func newConfigAuthority(path string, doc state.ConfigDoc, meta config.Projection, owner string) *configAuthority {
	a := &configAuthority{path: path, owner: owner, active: true, doc: doc, changed: make(chan struct{}, 1), write: config.WriteConfigRevision}
	_, a.disk, _ = readConfigDisk(path)
	a.current = config.Projection{Owner: a.owner, Revision: meta.Revision, Hash: doc.Hash(), State: configPending}
	if meta.Revision == "" || meta.Owner != owner || meta.Hash != a.current.Hash {
		a.current.Revision = ""
		return a
	}
	if raw, err := os.ReadFile(a.projectionPath()); err == nil {
		var saved config.Projection
		if json.Unmarshal(raw, &saved) == nil && saved.Owner == owner && saved.Revision == meta.Revision && saved.Hash == meta.Hash &&
			(saved.State == configPending || saved.State == configRejected || saved.State == configAccepted && saved.EventID != "") {
			a.current = saved
		}
	}
	return a
}

func (a *configAuthority) projectionPath() string { return a.path + ".projection.json" }

func (a *configAuthority) notify() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

func (a *configAuthority) commit(doc state.ConfigDoc) (config.Projection, error) {
	revision, err := randomToken()
	if err != nil {
		return config.Projection{}, err
	}
	next := config.Projection{Owner: a.owner, Revision: revision, Hash: doc.Hash(), State: configPending}
	raw, err := config.ConfigRevisionBytes(doc, next)
	if err != nil {
		return config.Projection{}, err
	}
	if err := a.checkDisk(); err != nil {
		return config.Projection{}, err
	}
	if err := a.write(a.path, doc, next); err != nil {
		var synced *config.DirectorySyncError
		if !errors.As(err, &synced) {
			return config.Projection{}, err
		}
		// Rename already changed the authoritative file. Do not claim unchanged.
		log.Printf("config commit: directory fsync failed after rename: %v", synced)
	}
	a.current, a.doc, a.active = next, doc, true
	a.disk = configDiskStamp{hash: sha256.Sum256(raw), valid: true, exists: true}
	a.notify()
	return next, nil
}

type configProjectionTransport interface {
	WatchConfigRelays(context.Context, func(string, bool))
	ConfigProjectionHead(context.Context, string) (state.ConfigDoc, state.Event, error)
	PublishConfigProjection(context.Context, state.ConfigDoc, []string, int64, func(state.Event, bool) bool) (state.Event, bool, bool, error)
}

func (a *configAuthority) run(ctx context.Context, transport configProjectionTransport) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	ready := map[string]bool{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		transport.WatchConfigRelays(ctx, func(relay string, connected bool) {
			mu.Lock()
			if connected {
				ready[relay] = true
			} else {
				delete(ready, relay)
			}
			mu.Unlock()
			if connected {
				a.notify()
			}
		})
	}()
	defer func() { cancel(); <-done }()
	var lastSigned int64
	var retry *time.Timer
	var retryWake <-chan time.Time
	dropRetry := func() {
		if retry != nil {
			retry.Stop()
			retry = nil
		}
		retryWake = nil
	}
	defer dropRetry()
	attempts := 0
	backoff := func() {
		if retry != nil || attempts >= 5 {
			return
		}
		retry = time.NewTimer(time.Second << attempts)
		retryWake = retry.C
		attempts++
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.changed:
			dropRetry()
			attempts = 0
		case <-retryWake:
			dropRetry()
		}
		mu.Lock()
		relays := make([]string, 0, len(ready))
		for relay := range ready {
			relays = append(relays, relay)
		}
		mu.Unlock()
		sort.Strings(relays)
		if len(relays) == 0 {
			continue
		}
		runtimeConfigCommitMu.Lock()
		current, doc, active := a.current, a.doc, a.active
		runtimeConfigCommitMu.Unlock()
		if !active {
			continue
		}
		after := max(lastSigned, current.CreatedAt)
		eligible := make([]string, 0, len(relays))
		mismatch := current.State != configAccepted
		transient := false
		for _, relay := range relays {
			attempt, end := context.WithTimeout(ctx, 15*time.Second)
			remote, event, err := transport.ConfigProjectionHead(attempt, relay)
			end()
			if err != nil && event.ID == "" && !errors.Is(err, state.ErrNotFound) {
				var closed *relaypool.RelayClosedError
				transient = transient || !errors.As(err, &closed)
				log.Printf("config projection: relay snapshot unavailable")
				continue
			}
			after = max(after, event.CreatedAt)
			eligible = append(eligible, relay)
			if err != nil || policy.NormalizeConfig(remote).Hash() != current.Hash || event.ID != current.EventID {
				mismatch = true
			}
		}
		if len(eligible) == 0 || !mismatch || ctx.Err() != nil {
			if transient && ctx.Err() == nil {
				backoff()
			}
			continue
		}
		attempt, end := context.WithTimeout(ctx, 30*time.Second)
		receiptSaved := true
		event, accepted, rejected, err := transport.PublishConfigProjection(attempt, doc, eligible, after, func(event state.Event, accepted bool) bool {
			status := configPending
			if accepted {
				status = configAccepted
			}
			receiptSaved = a.updateProjection(current, event, status)
			return receiptSaved
		})
		end()
		lastSigned = max(lastSigned, event.CreatedAt)
		if err != nil {
			log.Printf("config projection: one or more relay publishes did not succeed")
			if !accepted && !rejected && ctx.Err() == nil {
				backoff()
			}
		}
		if event.ID == "" || ctx.Err() != nil {
			continue
		}
		if !accepted && rejected {
			receiptSaved = a.updateProjection(current, event, configRejected)
		}
		if !receiptSaved {
			backoff()
		}
	}
}

// Accept only a receipt for the currently committed generation. An old
// acknowledgement must not authorize a conditional write against a new edit.
func (a *configAuthority) updateProjection(revision config.Projection, event state.Event, status string) bool {
	runtimeConfigCommitMu.Lock()
	defer runtimeConfigCommitMu.Unlock()
	if a.current.Revision != revision.Revision || a.current.Hash != revision.Hash {
		return false
	}
	next := a.current
	next.EventID, next.CreatedAt, next.State = event.ID, event.CreatedAt, status
	if next.Revision != "" {
		if err := writeJSONAtomic0600(a.projectionPath(), next); err != nil {
			log.Printf("config projection metadata write failed: %v", err)
			return false
		}
	}
	a.current = next
	return true
}
