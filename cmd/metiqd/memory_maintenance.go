package main

import (
	"context"
	"log"
	"time"

	suspendpkg "metiq/internal/gateway/suspend"
	"metiq/internal/memory"
	"metiq/internal/store/state"
)

// startMemoryMaintenance starts one compaction worker. Dreaming remains a
// separate, opt-in calendar job.
func startMemoryMaintenance(ctx context.Context, store memory.Store, currentConfig func() state.ConfigDoc, acceptWork func() bool, beginWork func() (*suspendpkg.Lease, error), changes <-chan struct{}) {
	if store == nil || currentConfig == nil {
		return
	}
	startDreamingJob(ctx, store, currentConfig, acceptWork)
	go runMemoryMaintenance(ctx, store, changes, acceptWork, beginWork, func() memory.MemoryCompactionPolicy {
		return memory.MemoryCompactionPolicyFromMap(memoryExtraConfig(currentConfig()))
	}, func() { runMemoryStartupHealth(ctx, store, currentConfig()) })
}

func runMemoryMaintenance(ctx context.Context, store memory.Store, changes <-chan struct{}, acceptWork func() bool, beginWork func() (*suspendpkg.Lease, error), policyFor func() memory.MemoryCompactionPolicy, startupHealth func()) {
	writes := memory.MaintenanceEvents(store)
	startup, retried := true, false
	var timer *time.Timer
	var scheduled <-chan time.Time
	var retryTimer bool
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		accept := acceptWork == nil || acceptWork()
		release := func() {}
		if accept && beginWork != nil {
			lease, err := beginWork()
			accept = err == nil
			if accept {
				release = func() {
					if err := lease.Release(); err != nil {
						log.Printf("memory maintenance lease release: %v", err)
					}
				}
			}
		}
		if accept {
			if startup && startupHealth != nil {
				startupHealth()
				startupHealth = nil
			}
			if writes == nil {
				// Legacy stores have no safe mutation watermark to schedule.
				// In particular Compact(0) is destructive on legacy adapters.
				release()
				return
			}
			policy := memory.NormalizeMemoryCompactionPolicy(policyFor())
			decision, result, ran, err := memory.CompactMemoryIfDue(ctx, store, policy, startup)
			next := decision.NextCheck
			if err != nil || decision.Skipped {
				if err != nil {
					log.Printf("memory compaction worker: %v", err)
				} else {
					log.Printf("memory compaction worker skipped reason=%s trigger=%s", decision.SkipReason, decision.Reason)
				}
				if !retried {
					next = policy.Now().Add(policy.CheckInterval)
					retryTimer = true
				}
			} else {
				startup = false
				if ran {
					log.Printf("memory compaction worker ran trigger=%s expired=%d deduped=%d supersession_fix=%d stale=%d", decision.Reason, result.Expired, result.Deduped, result.SupersessionFix, result.StaleFlagged)
				}
			}
			release()
			if !next.IsZero() {
				timer = time.NewTimer(next.Sub(policy.Now()))
				scheduled = timer.C
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-writes:
			retried = false
		case <-changes:
			retried = false
		case <-scheduled:
			retried = retryTimer
		}
		if timer != nil {
			timer.Stop()
			timer, scheduled, retryTimer = nil, nil, false
		}
	}
}

func runMemoryStartupHealth(ctx context.Context, store memory.Store, cfg state.ConfigDoc) {
	extra := memoryExtraConfig(cfg)
	if boolFromAny(extra["health_check_on_startup"]) || boolFromAny(extra["auto_fix_safe_issues"]) {
		report, err := memory.MemoryHealth(ctx, store)
		if err != nil {
			log.Printf("memory health startup check failed: %v", err)
		} else {
			log.Printf("memory health startup status=%s score=%.3f issues=%d", report.Status, report.HealthScore, len(report.Warnings))
			if boolFromAny(extra["auto_fix_safe_issues"]) && report.Status != "ok" {
				if repair, repairErr := memory.RepairMemoryHealth(ctx, store, memory.MemoryHealthRepairOptions{SafeOnly: true}); repairErr != nil {
					log.Printf("memory health safe repair failed: %v", repairErr)
				} else {
					log.Printf("memory health safe repair actions=%d score_before=%.3f score_after=%.3f", len(repair.Actions), repair.Before.HealthScore, repair.After.HealthScore)
				}
			}
		}
	}
}

func memoryExtraConfig(cfg state.ConfigDoc) map[string]any {
	if cfg.Extra == nil {
		return nil
	}
	if extra, ok := cfg.Extra["memory"].(map[string]any); ok {
		return extra
	}
	return nil
}

func boolFromAny(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1" || t == "yes"
	case float64:
		return t != 0
	case int:
		return t != 0
	}
	return false
}
