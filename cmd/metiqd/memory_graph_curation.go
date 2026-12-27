package main

import "fmt"

// Like the other graph worker settings, curation is configured at startup.
func graphCurationConfig(extra map[string]any) (enabled bool, err error) {
	raw, configured := extra["curation"]
	if !configured {
		return true, nil
	}
	curation, ok := raw.(map[string]any)
	if !ok {
		return false, fmt.Errorf("extra.memory.curation must be an object")
	}
	raw, configured = curation["enabled"]
	if !configured {
		return true, nil
	}
	enabled, ok = raw.(bool)
	if !ok {
		return false, fmt.Errorf("extra.memory.curation.enabled must be a boolean")
	}
	return enabled, nil
}
