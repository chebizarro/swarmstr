package diagnostics

import (
	"fmt"
	"os"

	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type Status string

const (
	Pass        Status = "pass"
	Warn        Status = "warn"
	Fail        Status = "fail"
	Unavailable Status = "unavailable"
)

type Check struct {
	ID      string `json:"id"`
	Status  Status `json:"status"`
	Message string `json:"message"`
}

type DoctorReport struct {
	Checks []Check `json:"checks"`
}

type MemoryCounts struct {
	Docs, Sessions int
}

// RuntimeDoctor takes the actual startup path and running config, not a
// default path or a second load of the settings on disk. Optional counts
// must come from a local index. It never probes remote dependencies.
func RuntimeDoctor(bootstrapPath string, cfg state.ConfigDoc, counts *MemoryCounts) DoctorReport {
	index := Check{"memory", Unavailable, "Local memory counts are unavailable."}
	if counts != nil {
		sessions := float64(counts.Sessions)
		index = MemoryIndex(float64(counts.Docs), &sessions)
	}
	return DoctorReport{Checks: []Check{
		{"admin", Unavailable, "HTTP admin reachability is not probed by the gateway."},
		BootstrapFile(bootstrapPath),
		index,
		RelayConfig(len(nostruntime.MergeRelayLists(cfg.Relays.Read, cfg.Relays.Write))),
	}}
}

func BootstrapFile(path string) Check {
	if path == "" {
		return Check{"bootstrap", Unavailable, "Bootstrap path is unavailable."}
	}
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return Check{"bootstrap", Pass, "Bootstrap file is present."}
	}
	return Check{"bootstrap", Fail, "Bootstrap file is missing or inaccessible."}
}

func RelayConfig(count int) Check {
	status := Pass
	if count == 0 {
		status = Warn
	}
	return Check{"relays", status, fmt.Sprintf("%d relay(s) configured", count)}
}

// MemoryIndex formats only counts; it never reads or returns index entries,
// backend diagnostic text, endpoints, or paths.
func MemoryIndex(docs float64, sessions *float64) Check {
	if sessions != nil {
		return Check{"memory", Pass, fmt.Sprintf("%.0f docs / %.0f sessions", docs, *sessions)}
	}
	return Check{"memory", Pass, fmt.Sprintf("%.0f docs", docs)}
}
