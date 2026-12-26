package tasks

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

type FleetIntakeOptions struct {
	StateDir        string
	ClaimUnassigned bool
	MaxConcurrent   int
	RunTurn         func(context.Context, FleetTaskView, bool)
}

// RunIntake reconciles the subscribed board after EOSE and on validated changes.
// Run exactly once per bridge. RunTurn must return when its turn finishes.
func (b *FleetTaskBridge) RunIntake(ctx context.Context, opts FleetIntakeOptions) error {
	if b.arbiter == "" || opts.RunTurn == nil || opts.StateDir == "" {
		return fmt.Errorf("fleet intake requires an arbiter, state directory and turn runner")
	}
	ctx, cancel := context.WithCancel(ctx)
	stopOnBridgeExit := context.AfterFunc(b.ctx, cancel)
	defer stopOnBridgeExit()
	defer cancel()
	pk, err := b.keyer.GetPublicKey(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(opts.StateDir, 0700); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.ctx.Done():
		return b.ctx.Err()
	case <-b.Ready():
	}
	limit := opts.MaxConcurrent
	if limit <= 0 {
		limit = 1
	}
	done := make(chan struct{}, limit)
	active := 0
	defer func() {
		cancel()
		for active > 0 {
			<-done
			active--
		}
	}()
	// A lost race must not spin on the same revision when another task
	// changes or a turn finishes. A new revision can be considered afresh.
	attempted := make(map[string]string)
	for ctx.Err() == nil {
		if active < limit {
			views := b.FleetTaskViews()
			sort.SliceStable(views, func(i, j int) bool { return views[i].Task.Priority < views[j].Task.Priority })
			byID := make(map[string]string, len(views))
			for _, v := range views {
				byID[v.Task.ID] = v.Task.Status
			}
			for _, view := range views {
				if active == limit || ctx.Err() != nil {
					break
				}
				task := view.Task
				if !fleetIntakeReady(task, pk.Hex(), opts.ClaimUnassigned, byID) {
					continue
				}
				key := sha256.Sum256([]byte(b.arbiter + "\x00" + task.Repository + "\x00" + task.ID + "\x00" + pk.Hex()))
				path := filepath.Join(opts.StateDir, fmt.Sprintf("%x.started", key))
				if _, err := os.Stat(path); err == nil {
					continue
				} else if !os.IsNotExist(err) {
					return err
				}
				claimed := task.Assignee == ""
				if claimed {
					if attempted[task.ID] == view.EffectiveEventID {
						continue
					}
					attempted[task.ID] = view.EffectiveEventID
					claim, err := b.ClaimFleetTask(ctx, task.ID, view.EffectiveEventID, pk.Hex())
					if err != nil {
						b.logf("fleet intake: claim not confirmed task=%s: %v", task.ID, err)
						continue
					}
					claim.Task.Priority = task.Priority
					view = claim
				}
				// Persist before dispatch. A crash after this marker can lose a
				// turn, but cannot replay a potentially side-effecting turn.
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if os.IsExist(err) {
					continue
				}
				if err != nil {
					return err
				}
				if err := f.Close(); err != nil {
					return err
				}
				active++
				go func(v FleetTaskView, claimed bool) {
					defer func() { done <- struct{}{} }()
					opts.RunTurn(ctx, v, claimed)
				}(view, claimed)
			}
		}
		select {
		case <-ctx.Done():
		case <-b.intakeWake:
		case <-done:
			active--
		}
	}
	return ctx.Err()
}

func fleetIntakeReady(task TaskDocument, local string, claimUnassigned bool, statuses map[string]string) bool {
	if task.Status != "open" || (task.Assignee != local && !(task.Assignee == "" && claimUnassigned)) {
		return false
	}
	for _, dep := range task.Dependencies {
		if statuses[dep.DependsOnID] != "closed" {
			return false
		}
	}
	return true
}
