// Package config – ConfigDoc semantic validation.
//
// ValidateConfigDoc checks the logical consistency of a ConfigDoc without
// mutating it.  Errors are collected and returned so callers can decide
// whether to reject (hard error) or warn.

package config

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"git.sharegap.net/cascadia/cascadia-go/board"

	"metiq/internal/store/state"
)

// ValidateConfigDoc validates the semantic constraints of a ConfigDoc.
// It does not enforce schema shape (that is handled by JSON unmarshalling);
// instead it checks values that are structurally valid JSON but logically wrong,
// such as malformed relay URLs or unknown DM policy strings.
//
// All errors are collected; an empty slice means the document is valid.
func ValidateConfigDoc(doc state.ConfigDoc) []error {
	var errs []error

	errs = append(errs, validateDMPolicy(doc.DM)...)
	errs = append(errs, validateRelays(doc.Relays)...)
	errs = append(errs, validateAgentPolicy(doc.Agent)...)
	errs = append(errs, validateAgents(doc.Agents)...)
	errs = append(errs, validateProviders(doc.Providers)...)
	errs = append(errs, validateSession(doc.Session)...)
	errs = append(errs, validateHeartbeat(doc.Heartbeat)...)
	errs = append(errs, validateTTS(doc.TTS)...)
	errs = append(errs, validateFIPS(doc.FIPS)...)
	errs = append(errs, validateFleetTasks(doc.FleetTasks)...)
	errs = append(errs, validateGRPCConfigDocExtra(doc.Extra)...)
	errs = append(errs, validateLightningConfigDocExtra(doc.Extra)...)

	return errs
}

// ── DM Policy ─────────────────────────────────────────────────────────────────

var validDMPolicies = map[string]bool{
	"pairing":   true,
	"allowlist": true,
	"open":      true,
	"disabled":  true,
}

func validateDMPolicy(p state.DMPolicy) []error {
	if p.Policy == "" {
		return nil // unset is allowed (defaults applied at runtime)
	}
	if !validDMPolicies[p.Policy] {
		return []error{fmt.Errorf("dm.policy: unknown value %q (valid: pairing, allowlist, open, disabled)", p.Policy)}
	}
	return nil
}

// ── Relays ────────────────────────────────────────────────────────────────────

func validateRelays(r state.RelayPolicy) []error {
	var errs []error
	for i, u := range r.Read {
		if err := validateRelayURL(u); err != nil {
			errs = append(errs, fmt.Errorf("relays.read[%d] %q: %w", i, u, err))
		}
	}
	for i, u := range r.Write {
		if err := validateRelayURL(u); err != nil {
			errs = append(errs, fmt.Errorf("relays.write[%d] %q: %w", i, u, err))
		}
	}
	return errs
}

func validateRelayURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("malformed URL: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return fmt.Errorf("scheme must be ws or wss (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("missing host")
	}
	return nil
}

// ── Fleet tasks ────────────────────────────────────────────────────────────────

func validateFleetTasks(cfg state.FleetTasksConfig) []error {
	var errs []error
	if cfg.MaxFutureSkewSeconds < 0 {
		errs = append(errs, fmt.Errorf("fleet_tasks.max_future_skew_seconds cannot be negative"))
	}
	if cfg.ClaimSettlementSeconds < 0 {
		errs = append(errs, fmt.Errorf("fleet_tasks.claim_settlement_seconds cannot be negative"))
	}
	validateKeys := func(path string, keys []string) {
		seen := map[string]struct{}{}
		for i, key := range keys {
			key = strings.ToLower(strings.TrimSpace(key))
			decoded, err := hex.DecodeString(key)
			if err != nil || len(decoded) != 32 {
				errs = append(errs, fmt.Errorf("%s[%d] must be a 64-character hex pubkey", path, i))
				continue
			}
			if _, ok := seen[key]; ok {
				errs = append(errs, fmt.Errorf("%s[%d] duplicates pubkey %s", path, i, key))
			}
			seen[key] = struct{}{}
		}
	}
	arbiter := strings.ToLower(strings.TrimSpace(cfg.ArbiterPubkey))
	if arbiter != "" {
		validateKeys("fleet_tasks.arbiter_pubkey", []string{arbiter})
		trusted := false
		for _, key := range cfg.TrustedPubKeys {
			trusted = trusted || strings.EqualFold(strings.TrimSpace(key), arbiter)
		}
		if !trusted {
			errs = append(errs, fmt.Errorf("fleet_tasks.arbiter_pubkey must be in trusted_pubkeys"))
		}
	}
	if b := cfg.Board; b != nil {
		if arbiter != "" {
			errs = append(errs, fmt.Errorf("fleet_tasks.board and arbiter_pubkey are mutually exclusive"))
		}
		if err := validateRelayURL(b.Relay); err != nil {
			errs = append(errs, fmt.Errorf("fleet_tasks.board.relay: %w", err))
		}
		validateKeys("fleet_tasks.board.relay_pubkey", []string{b.RelayPubkey})
		validateKeys("fleet_tasks.board.issuers", b.Issuers)
		if len(b.Issuers) == 0 {
			errs = append(errs, fmt.Errorf("fleet_tasks.board.issuers requires at least one board owner"))
		}
		for _, role := range cfg.Intake.Roles {
			if !slices.Contains(board.Roles(), role) {
				errs = append(errs, fmt.Errorf("fleet_tasks.intake.roles: unknown role %q", role))
			}
		}
	}
	if cfg.Intake.Enabled && (!cfg.Enabled || (arbiter == "" && cfg.Board == nil)) {
		errs = append(errs, fmt.Errorf("fleet_tasks.intake requires enabled fleet_tasks and either board or arbiter_pubkey"))
	}
	if cfg.Intake.MaxConcurrent < 0 {
		errs = append(errs, fmt.Errorf("fleet_tasks.intake.max_concurrent cannot be negative"))
	}
	validateKeys("fleet_tasks.trusted_pubkeys", cfg.TrustedPubKeys)
	validateKeys("fleet_tasks.trusted_collection_pubkeys", cfg.TrustedCollectionPubKeys)
	trustedCollections := map[string]struct{}{}
	for _, key := range cfg.TrustedCollectionPubKeys {
		trustedCollections[strings.ToLower(strings.TrimSpace(key))] = struct{}{}
	}
	seenSources := map[string]struct{}{}
	for i, source := range cfg.CollectionSources {
		author := strings.ToLower(strings.TrimSpace(source.Author))
		decoded, err := hex.DecodeString(author)
		if err != nil || len(decoded) != 32 {
			errs = append(errs, fmt.Errorf("fleet_tasks.collection_sources[%d].author must be a 64-character hex pubkey", i))
		} else if _, ok := trustedCollections[author]; !ok {
			errs = append(errs, fmt.Errorf("fleet_tasks.collection_sources[%d].author is not in trusted_collection_pubkeys", i))
		}
		collectionType := strings.ToLower(strings.TrimSpace(source.Type))
		if collectionType != "queue" && collectionType != "epic" {
			errs = append(errs, fmt.Errorf("fleet_tasks.collection_sources[%d].type must be queue or epic", i))
		}
		id := strings.TrimSpace(source.ID)
		if id == "" {
			errs = append(errs, fmt.Errorf("fleet_tasks.collection_sources[%d].id is required", i))
		}
		key := author + "|" + collectionType + ":" + id
		if _, ok := seenSources[key]; ok {
			errs = append(errs, fmt.Errorf("fleet_tasks.collection_sources[%d] duplicates %s", i, key))
		}
		seenSources[key] = struct{}{}
	}
	seenRelays := map[string]struct{}{}
	for i, relay := range cfg.Relays {
		if err := validateRelayURL(relay); err != nil {
			errs = append(errs, fmt.Errorf("fleet_tasks.relays[%d] %q: %w", i, relay, err))
		}
		trimmed := strings.TrimSpace(relay)
		if _, ok := seenRelays[trimmed]; ok {
			errs = append(errs, fmt.Errorf("fleet_tasks.relays[%d] duplicates %q", i, trimmed))
		}
		seenRelays[trimmed] = struct{}{}
	}
	if cfg.Enabled && cfg.Board == nil {
		if len(cfg.TrustedPubKeys) == 0 {
			errs = append(errs, fmt.Errorf("fleet_tasks.trusted_pubkeys is required when enabled"))
		}
		if len(cfg.TrustedCollectionPubKeys) == 0 {
			errs = append(errs, fmt.Errorf("fleet_tasks.trusted_collection_pubkeys is required when enabled"))
		}
		if len(cfg.Relays) == 0 {
			errs = append(errs, fmt.Errorf("fleet_tasks.relays is required when enabled"))
		}
	}
	return errs
}

// ── Agent Policy ──────────────────────────────────────────────────────────────

// knownModels is a lightweight set of known model identifiers.
// The empty string is deliberately excluded (means "use default").
var knownModels = map[string]bool{
	"echo":         true,
	"http":         true,
	"http-default": true,
}

func validateAgentPolicy(a state.AgentPolicy) []error {
	// Model identifiers are intentionally open-ended for provider compatibility.
	// Keep this non-blocking so third-party/custom/OpenClaw model strings remain valid.
	return nil
}

func validateAgents(agents state.AgentsConfig) []error {
	var errs []error
	for i, ag := range agents {
		if raw := strings.TrimSpace(string(ag.MemoryScope)); raw != "" && !ag.MemoryScope.Valid() {
			errs = append(errs, fmt.Errorf("agents[%d].memory_scope: unknown value %q (valid: user, project, local)", i, raw))
		}
		if ag.LightModelThreshold < 0 || ag.LightModelThreshold > 1 {
			errs = append(errs, fmt.Errorf("agents[%d].light_model_threshold must be between 0 and 1 (got %v)", i, ag.LightModelThreshold))
		}
		if ag.LightModelThreshold != 0 && strings.TrimSpace(ag.LightModel) == "" {
			errs = append(errs, fmt.Errorf("agents[%d].light_model_threshold requires light_model", i))
		}
	}
	return errs
}

// ── Providers ─────────────────────────────────────────────────────────────────

func validateProviders(p state.ProvidersConfig) []error {
	var errs []error
	for name, entry := range p {
		if entry.BaseURL != "" {
			if err := validateHTTPURL(entry.BaseURL); err != nil {
				errs = append(errs, fmt.Errorf("providers.%s.base_url: %w", name, err))
			}
		}
	}
	return errs
}

func validateHTTPURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("malformed URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("missing host")
	}
	return nil
}

// ── Session ───────────────────────────────────────────────────────────────────

func validateSession(s state.SessionConfig) []error {
	var errs []error
	if s.TTLSeconds < 0 {
		errs = append(errs, fmt.Errorf("session.ttl_seconds must be >= 0 (got %d)", s.TTLSeconds))
	}
	if s.PruneAfterDays < 0 {
		errs = append(errs, fmt.Errorf("session.prune_after_days must be >= 0 (got %d)", s.PruneAfterDays))
	}
	if s.PruneIdleAfterDays < 0 {
		errs = append(errs, fmt.Errorf("session.prune_idle_after_days must be >= 0 (got %d)", s.PruneIdleAfterDays))
	}
	return errs
}

// ── Heartbeat ─────────────────────────────────────────────────────────────────

func validateHeartbeat(h state.HeartbeatConfig) []error {
	if h.Enabled && h.IntervalMS < 0 {
		return []error{fmt.Errorf("heartbeat.interval_ms must be >= 0 (got %d)", h.IntervalMS)}
	}
	return nil
}

// ── TTS ───────────────────────────────────────────────────────────────────────

func validateTTS(t state.TTSConfig) []error {
	// No hard constraints beyond structure; provider names are open-ended.
	return nil
}

// ── FIPS ──────────────────────────────────────────────────────────────────────

func validateFIPS(f state.FIPSConfig) []error {
	if !f.Enabled {
		return nil // disabled — skip all validation
	}
	var errs []error

	// Transport preference must be a known value.
	if f.TransportPref != "" {
		if _, ok := state.ParseFIPSTransportPref(f.TransportPref); !ok {
			errs = append(errs, fmt.Errorf("fips.transport_pref: unknown value %q (valid: fips-first, relay-first, fips-only)", f.TransportPref))
		}
	}

	// Port numbers must be in valid range.
	if f.AgentPort < 0 || f.AgentPort > 65535 {
		errs = append(errs, fmt.Errorf("fips.agent_port: must be 0–65535 (got %d)", f.AgentPort))
	}
	if f.ControlPort < 0 || f.ControlPort > 65535 {
		errs = append(errs, fmt.Errorf("fips.control_port: must be 0–65535 (got %d)", f.ControlPort))
	}

	// Peer npubs should be parseable.
	for i, peer := range f.Peers {
		peer = strings.TrimSpace(peer)
		if peer == "" {
			errs = append(errs, fmt.Errorf("fips.peers[%d]: empty peer", i))
			continue
		}
		if !strings.HasPrefix(peer, "npub1") && len(peer) != 64 {
			errs = append(errs, fmt.Errorf("fips.peers[%d] %q: expected npub or 64-char hex pubkey", i, peer))
		}
	}

	return errs
}
