// Package runtime – NIP-65 relay selection protocol.
//
// NIP-65 defines kind:10002 relay list metadata events. Each relay URL is tagged
// with "read", "write", or both (no marker = both). This file implements:
//
//   - RelaySelector: fetches and caches NIP-65 relay lists for pubkeys
//   - Outbox model relay selection: when writing TO someone, use their read relays;
//     when reading FROM someone, use their write relays
//   - Self relay list publication and subscription (bidirectional sync)
//   - Startup publishing of the agent's own NIP-65 relay list
package runtime

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	nostr "fiatjaf.com/nostr"

	"metiq/internal/nostr/relaypool"
)

// NIP65RelayEntry represents a single relay in a kind:10002 event.
type NIP65RelayEntry struct {
	URL   string
	Read  bool
	Write bool
}

// NIP65RelayList is a decoded kind:10002 relay list metadata event.
type NIP65RelayList struct {
	PubKey    string
	Entries   []NIP65RelayEntry
	CreatedAt int64
	EventID   string
}

// ReadRelays returns only relays marked for reading.
func (l *NIP65RelayList) ReadRelays() []string {
	out := make([]string, 0, len(l.Entries))
	for _, e := range l.Entries {
		if e.Read {
			out = append(out, e.URL)
		}
	}
	return out
}

// WriteRelays returns only relays marked for writing.
func (l *NIP65RelayList) WriteRelays() []string {
	out := make([]string, 0, len(l.Entries))
	for _, e := range l.Entries {
		if e.Write {
			out = append(out, e.URL)
		}
	}
	return out
}

// AllRelays returns all unique relay URLs regardless of read/write designation.
func (l *NIP65RelayList) AllRelays() []string {
	seen := make(map[string]struct{}, len(l.Entries))
	out := make([]string, 0, len(l.Entries))
	for _, e := range l.Entries {
		if _, ok := seen[e.URL]; !ok {
			seen[e.URL] = struct{}{}
			out = append(out, e.URL)
		}
	}
	return out
}

// ─── Relay Selector ──────────────────────────────────────────────────────────

type relaySelectorEntry struct {
	list      *NIP65RelayList
	fetchedAt time.Time
}

func cloneNIP65RelayList(list *NIP65RelayList) *NIP65RelayList {
	if list == nil {
		return nil
	}
	clone := &NIP65RelayList{
		PubKey:    list.PubKey,
		CreatedAt: list.CreatedAt,
		EventID:   list.EventID,
	}
	if len(list.Entries) > 0 {
		clone.Entries = append([]NIP65RelayEntry(nil), list.Entries...)
	}
	return clone
}

// RelaySelector fetches, caches, and applies NIP-65 relay lists for outbox model
// relay selection. It is the central component for Nostr-native relay routing.
type RelaySelector struct {
	mu       sync.RWMutex
	cache    map[string]*relaySelectorEntry // keyed by hex pubkey
	cacheTTL time.Duration

	// fallbackRead and fallbackWrite are used when a pubkey has no NIP-65 list.
	fallbackRead  []string
	fallbackWrite []string
	fallbackMu    sync.RWMutex
}

// NewRelaySelector creates a new RelaySelector with the given fallback relays.
func NewRelaySelector(fallbackRead, fallbackWrite []string) *RelaySelector {
	return &RelaySelector{
		cache:         make(map[string]*relaySelectorEntry),
		cacheTTL:      30 * time.Minute,
		fallbackRead:  append([]string{}, fallbackRead...),
		fallbackWrite: append([]string{}, fallbackWrite...),
	}
}

// SetFallbacks updates the fallback relay lists (called when local config changes).
func (s *RelaySelector) SetFallbacks(read, write []string) {
	s.fallbackMu.Lock()
	s.fallbackRead = append([]string{}, read...)
	s.fallbackWrite = append([]string{}, write...)
	s.fallbackMu.Unlock()
}

// FallbackRead returns a copy of the current fallback read relays.
func (s *RelaySelector) FallbackRead() []string {
	s.fallbackMu.RLock()
	defer s.fallbackMu.RUnlock()
	out := make([]string, len(s.fallbackRead))
	copy(out, s.fallbackRead)
	return out
}

// FallbackWrite returns a copy of the current fallback write relays.
func (s *RelaySelector) FallbackWrite() []string {
	s.fallbackMu.RLock()
	defer s.fallbackMu.RUnlock()
	out := make([]string, len(s.fallbackWrite))
	copy(out, s.fallbackWrite)
	return out
}

// Get returns the cached NIP-65 list for a pubkey, or nil if not cached/expired.
func (s *RelaySelector) Get(pubkey string) *NIP65RelayList {
	key := strings.ToLower(pubkey)

	s.mu.RLock()
	e, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return nil
	}
	if time.Since(e.fetchedAt) > s.cacheTTL {
		// Evict expired entries to avoid unbounded growth.
		s.mu.Lock()
		delete(s.cache, key)
		s.mu.Unlock()
		return nil
	}
	return cloneNIP65RelayList(e.list)
}

// Put stores a NIP-65 list in the cache. Replaceable metadata ordering is
// preserved for decoded lists that carry CreatedAt/EventID: older lists, or
// equal-timestamp lists with a lower event-id tie-break, must not overwrite a
// newer cached list.
func (s *RelaySelector) Put(list *NIP65RelayList) {
	if list == nil {
		return
	}
	cloned := cloneNIP65RelayList(list)
	key := strings.ToLower(cloned.PubKey)
	now := time.Now()
	s.mu.Lock()
	if current, ok := s.cache[key]; ok && !isNewerRelaySelectorList(current.list, cloned) {
		// Refresh the fetch timestamp for the same replaceable event without
		// letting stale metadata replace the cached routing contents.
		if current.list != nil && relaySelectorListSameReplaceable(current.list, cloned) {
			current.fetchedAt = now
		}
		s.mu.Unlock()
		return
	}
	s.cache[key] = &relaySelectorEntry{
		list:      cloned,
		fetchedAt: now,
	}
	s.mu.Unlock()
}

func isNewerRelaySelectorList(current, candidate *NIP65RelayList) bool {
	if current == nil {
		return true
	}
	if candidate == nil {
		return false
	}
	if candidate.CreatedAt > current.CreatedAt {
		return true
	}
	if candidate.CreatedAt < current.CreatedAt {
		return false
	}
	if candidate.EventID == current.EventID {
		// Lists without replaceable-event metadata are caller-supplied cache
		// entries; keep Put usable as a normal cache update for that case.
		return candidate.EventID == "" && candidate.CreatedAt == 0 && current.CreatedAt == 0
	}
	if candidate.EventID == "" {
		return false
	}
	if current.EventID == "" {
		return true
	}
	return strings.Compare(candidate.EventID, current.EventID) > 0
}

func relaySelectorListSameReplaceable(a, b *NIP65RelayList) bool {
	if a == nil || b == nil {
		return false
	}
	return a.CreatedAt == b.CreatedAt && a.EventID == b.EventID
}

// Invalidate removes a pubkey from the cache.
func (s *RelaySelector) Invalidate(pubkey string) {
	s.mu.Lock()
	delete(s.cache, strings.ToLower(pubkey))
	s.mu.Unlock()
}

// FetchAndCache queries relays for a pubkey's NIP-65 list and caches the result.
func (s *RelaySelector) FetchAndCache(ctx context.Context, pool *relaypool.Pool, queryRelays []string, pubkey string) (*NIP65RelayList, error) {
	list, err := FetchNIP65(ctx, pool, queryRelays, pubkey)
	if err != nil {
		return nil, err
	}
	s.Put(list)
	return cloneNIP65RelayList(list), nil
}

// ── NIP-65 relay selection semantics ─────────────────────────────────────────
//
// Spec summary:
//   - When downloading events **from** a user, clients SHOULD use the user's **write** relays.
//   - When downloading events **about** a user (mentions/tags), clients SHOULD use the user's **read** relays.
//   - When publishing an event, clients SHOULD:
//       * Send to the author's **write** relays
//       * Send to all **read** relays of each tagged user

// RelaysForPublishingAsAuthor returns relays to publish an event authored by pubkey.
// Per NIP-65: publish to the author's WRITE relays.
func (s *RelaySelector) RelaysForPublishingAsAuthor(ctx context.Context, pool *relaypool.Pool, queryRelays []string, authorPubkey string) []string {
	list := s.Get(authorPubkey)
	if list == nil {
		var err error
		list, err = s.FetchAndCache(ctx, pool, queryRelays, authorPubkey)
		if err != nil || list == nil {
			return MergeRelayLists(s.FallbackRead(), s.FallbackWrite())
		}
	}
	writeRelays := list.WriteRelays()
	if len(writeRelays) == 0 {
		return MergeRelayLists(s.FallbackRead(), s.FallbackWrite())
	}
	return writeRelays
}

// RelaysForDownloadingFrom returns relays to fetch events FROM a user.
// Per NIP-65: use the user's WRITE relays.
func (s *RelaySelector) RelaysForDownloadingFrom(ctx context.Context, pool *relaypool.Pool, queryRelays []string, sourcePubkey string) []string {
	list := s.Get(sourcePubkey)
	if list == nil {
		var err error
		list, err = s.FetchAndCache(ctx, pool, queryRelays, sourcePubkey)
		if err != nil || list == nil {
			return MergeRelayLists(s.FallbackRead(), s.FallbackWrite())
		}
	}
	writeRelays := list.WriteRelays()
	if len(writeRelays) == 0 {
		return MergeRelayLists(s.FallbackRead(), s.FallbackWrite())
	}
	return writeRelays
}

// RelaysForDownloadingAbout returns relays to fetch events ABOUT a user (mentions/tags).
// Per NIP-65: use the user's READ relays.
func (s *RelaySelector) RelaysForDownloadingAbout(ctx context.Context, pool *relaypool.Pool, queryRelays []string, targetPubkey string) []string {
	list := s.Get(targetPubkey)
	if list == nil {
		var err error
		list, err = s.FetchAndCache(ctx, pool, queryRelays, targetPubkey)
		if err != nil || list == nil {
			return MergeRelayLists(s.FallbackRead(), s.FallbackWrite())
		}
	}
	readRelays := list.ReadRelays()
	if len(readRelays) == 0 {
		return MergeRelayLists(s.FallbackRead(), s.FallbackWrite())
	}
	return readRelays
}

// ── NIP-65 event fetch/decode/publish ────────────────────────────────────────

// FetchNIP65 fetches the latest kind:10002 relay list for a pubkey.
func FetchNIP65(ctx context.Context, pool *relaypool.Pool, relays []string, pubkey string) (*NIP65RelayList, error) {
	if pool == nil {
		return nil, fmt.Errorf("nip65: pool is required")
	}
	pk, err := ParsePubKey(pubkey)
	if err != nil {
		return nil, fmt.Errorf("nip65: invalid pubkey: %w", err)
	}

	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{10002},
		Authors: []nostr.PubKey{pk},
		Limit:   1,
	}

	best := selectLatestVerifiedMetadataEvent(
		pool.FetchMany(ctx2, relays, filter, nostr.SubscriptionOptions{}),
		pk,
		10002,
	)
	if best == nil {
		return nil, fmt.Errorf("nip65: no relay list found for %s", pubkey)
	}

	return DecodeNIP65Event(*best), nil
}

func metadataValidationFailure(ev nostr.Event, expectedAuthor nostr.PubKey, expectedKind nostr.Kind) string {
	if ev.Kind != expectedKind {
		return fmt.Sprintf("unexpected_kind:%d", ev.Kind)
	}
	if ev.PubKey != expectedAuthor {
		return "unexpected_author"
	}
	if !ev.CheckID() {
		return "invalid_id"
	}
	if !ev.VerifySignature() {
		return "invalid_signature"
	}
	if timestampTooFarFuture(int64(ev.CreatedAt), time.Now(), inboundEventMaxFutureSkew) {
		return "created_at_future"
	}
	return ""
}

func isVerifiedMetadataEvent(ev nostr.Event, expectedAuthor nostr.PubKey, expectedKind nostr.Kind) bool {
	return metadataValidationFailure(ev, expectedAuthor, expectedKind) == ""
}

func metadataRelayURL(re nostr.RelayEvent) string {
	if re.Relay == nil {
		return ""
	}
	return strings.TrimSpace(re.Relay.URL)
}

func shortPubKey(pk nostr.PubKey) string {
	hex := pk.Hex()
	return hex[:MinInt(12, len(hex))]
}

func shortEventID(id nostr.ID) string {
	hex := id.Hex()
	return hex[:MinInt(12, len(hex))]
}

func logInvalidMetadataEvent(fn string, re nostr.RelayEvent, expectedAuthor nostr.PubKey, expectedKind nostr.Kind, reason string) {
	ev := re.Event
	log.Printf("nip65: dropped invalid metadata event func=%s reason=%s relay=%s event=%s kind=%d author=%s expected_kind=%d expected_author=%s",
		fn,
		reason,
		metadataRelayURL(re),
		shortEventID(ev.ID),
		ev.Kind,
		shortPubKey(ev.PubKey),
		expectedKind,
		shortPubKey(expectedAuthor),
	)
}

func logStaleMetadataEvent(fn string, re nostr.RelayEvent, current *nostr.Event) {
	ev := re.Event
	currentID := ""
	currentCreatedAt := int64(0)
	if current != nil {
		currentID = shortEventID(current.ID)
		currentCreatedAt = int64(current.CreatedAt)
	}
	log.Printf("nip65: ignored stale replaceable metadata func=%s relay=%s event=%s created_at=%d best_event=%s best_created_at=%d",
		fn,
		metadataRelayURL(re),
		shortEventID(ev.ID),
		int64(ev.CreatedAt),
		currentID,
		currentCreatedAt,
	)
}

func selectLatestVerifiedMetadataEvent(events <-chan nostr.RelayEvent, expectedAuthor nostr.PubKey, expectedKind nostr.Kind) *nostr.Event {
	var best *nostr.Event
	for re := range events {
		ev := re.Event
		if reason := metadataValidationFailure(ev, expectedAuthor, expectedKind); reason != "" {
			logInvalidMetadataEvent("selectLatestVerifiedMetadataEvent", re, expectedAuthor, expectedKind, reason)
			continue
		}
		if !isNewerReplaceableMetadataEvent(best, ev) {
			logStaleMetadataEvent("selectLatestVerifiedMetadataEvent", re, best)
			continue
		}
		cp := ev
		best = &cp
	}
	return best
}

func isNewerReplaceableMetadataEvent(current *nostr.Event, candidate nostr.Event) bool {
	if current == nil {
		return true
	}
	if candidate.CreatedAt > current.CreatedAt {
		return true
	}
	if candidate.CreatedAt < current.CreatedAt {
		return false
	}
	return strings.Compare(candidate.ID.Hex(), current.ID.Hex()) > 0
}

type nip65SelfSyncState struct {
	pk               nostr.PubKey
	best             *nostr.Event
	lastAppliedRead  []string
	lastAppliedWrite []string
	eoseDone         bool
	onRelayUpdate    func(read, write []string)
}

func newNIP65SelfSyncState(pk nostr.PubKey, onRelayUpdate func(read, write []string)) *nip65SelfSyncState {
	return &nip65SelfSyncState{pk: pk, onRelayUpdate: onRelayUpdate}
}

func (s *nip65SelfSyncState) consider(re nostr.RelayEvent) bool {
	ev := re.Event
	if reason := metadataValidationFailure(ev, s.pk, 10002); reason != "" {
		logInvalidMetadataEvent("runNIP65SelfSyncLoop", re, s.pk, 10002, reason)
		return false
	}
	if !isNewerReplaceableMetadataEvent(s.best, ev) {
		logStaleMetadataEvent("runNIP65SelfSyncLoop", re, s.best)
		return false
	}
	cp := ev
	s.best = &cp
	return true
}

func (s *nip65SelfSyncState) apply(ev nostr.Event, startup bool) {
	list := DecodeNIP65Event(ev)
	readRelays := list.ReadRelays()
	writeRelays := list.WriteRelays()
	if relaySliceEqual(s.lastAppliedRead, readRelays) && relaySliceEqual(s.lastAppliedWrite, writeRelays) {
		return
	}
	s.lastAppliedRead = append([]string{}, readRelays...)
	s.lastAppliedWrite = append([]string{}, writeRelays...)
	if startup {
		log.Printf("nip65: applying initial remote relay list after EOSE (event=%s, read=%d, write=%d)",
			ev.ID.Hex()[:MinInt(12, len(ev.ID.Hex()))], len(readRelays), len(writeRelays))
	} else {
		log.Printf("nip65: detected remote relay list update (event=%s, read=%d, write=%d)",
			ev.ID.Hex()[:MinInt(12, len(ev.ID.Hex()))], len(readRelays), len(writeRelays))
	}
	if s.onRelayUpdate != nil {
		s.onRelayUpdate(readRelays, writeRelays)
	}
}

func (s *nip65SelfSyncState) handleEvent(re nostr.RelayEvent) {
	if s.consider(re) && s.eoseDone && s.best != nil {
		s.apply(*s.best, false)
	}
}

func (s *nip65SelfSyncState) handleEOSE(events <-chan nostr.RelayEvent) <-chan nostr.RelayEvent {
	if s.eoseDone {
		return events
	}
	for {
		select {
		case re, ok := <-events:
			if !ok {
				events = nil
				s.eoseDone = true
				if s.best != nil {
					s.apply(*s.best, true)
				}
				return events
			}
			s.consider(re)
		default:
			s.eoseDone = true
			if s.best != nil {
				s.apply(*s.best, true)
			}
			log.Printf("nip65: self-sync EOSE received, watching for remote relay list changes")
			return events
		}
	}
}

func runNIP65SelfSyncLoop(ctx context.Context, pk nostr.PubKey, events <-chan nostr.RelayEvent, eoseCh <-chan struct{}, onRelayUpdate func(read, write []string)) {
	state := newNIP65SelfSyncState(pk, onRelayUpdate)
	for {
		select {
		case re, ok := <-events:
			if !ok {
				return
			}
			state.handleEvent(re)
		case <-eoseCh:
			events = state.handleEOSE(events)
			eoseCh = nil
		case <-ctx.Done():
			return
		}
	}
}

// DecodeNIP65Event parses a kind:10002 event into a NIP65RelayList.
func DecodeNIP65Event(ev nostr.Event) *NIP65RelayList {
	list := &NIP65RelayList{
		PubKey:    ev.PubKey.Hex(),
		CreatedAt: int64(ev.CreatedAt),
		EventID:   ev.ID.Hex(),
	}
	for _, tag := range ev.Tags {
		if len(tag) < 2 || tag[0] != "r" {
			continue
		}
		entry := NIP65RelayEntry{URL: tag[1]}
		if len(tag) == 2 {
			// No marker = both read and write
			entry.Read = true
			entry.Write = true
		} else {
			switch tag[2] {
			case "read":
				entry.Read = true
			case "write":
				entry.Write = true
			default:
				// Unknown marker: treat as both
				entry.Read = true
				entry.Write = true
			}
		}
		list.Entries = append(list.Entries, entry)
	}
	return list
}

// PublishNIP65 publishes a kind:10002 relay list metadata event.
func PublishNIP65(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, publishRelays []string, readRelays, writeRelays, bothRelays []string) (string, error) {
	if pool == nil {
		return "", fmt.Errorf("nip65: pool is required")
	}
	if keyer == nil {
		return "", fmt.Errorf("nip65: keyer is required")
	}
	tags := nostr.Tags{}
	for _, r := range bothRelays {
		tags = append(tags, nostr.Tag{"r", r})
	}
	for _, r := range readRelays {
		tags = append(tags, nostr.Tag{"r", r, "read"})
	}
	for _, r := range writeRelays {
		tags = append(tags, nostr.Tag{"r", r, "write"})
	}

	evt := nostr.Event{
		Kind:      nostr.KindRelayListMetadata,
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   "",
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("nip65: sign event: %w", err)
	}

	published := 0
	var lastErr error
	for result := range pool.PublishMany(ctx, publishRelays, evt) {
		if result.Error == nil {
			published++
		} else {
			lastErr = fmt.Errorf("relay %s: %w", result.RelayURL, result.Error)
		}
	}
	if published == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("no relay accepted publish")
		}
		return "", lastErr
	}
	return evt.ID.Hex(), nil
}

// PublishNIP02ContactList publishes a kind:3 contacts/follows event.
func PublishNIP02ContactList(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, publishRelays []string, contacts []NIP02Contact) (string, error) {
	if pool == nil {
		return "", fmt.Errorf("nip02: pool is required")
	}
	if keyer == nil {
		return "", fmt.Errorf("nip02: keyer is required")
	}
	tags := nostr.Tags{}
	for _, c := range contacts {
		tag := nostr.Tag{"p", c.PubKey}
		if c.Relay != "" {
			tag = append(tag, c.Relay)
		} else {
			tag = append(tag, "")
		}
		if c.Petname != "" {
			tag = append(tag, c.Petname)
		}
		tags = append(tags, tag)
	}

	evt := nostr.Event{
		Kind:      nostr.KindFollowList,
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   "",
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("nip02: sign event: %w", err)
	}

	published := 0
	var lastErr error
	for result := range pool.PublishMany(ctx, publishRelays, evt) {
		if result.Error == nil {
			published++
		} else {
			lastErr = fmt.Errorf("relay %s: %w", result.RelayURL, result.Error)
		}
	}
	if published == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("no relay accepted publish")
		}
		return "", lastErr
	}
	return evt.ID.Hex(), nil
}

// NIP02Contact represents a single contact in a kind:3 event.
type NIP02Contact struct {
	PubKey  string
	Relay   string
	Petname string
}

// FetchNIP02Contacts fetches the latest kind:3 contact list for a pubkey.
func FetchNIP02Contacts(ctx context.Context, pool *relaypool.Pool, relays []string, pubkey string) ([]NIP02Contact, string, error) {
	if pool == nil {
		return nil, "", fmt.Errorf("nip02: pool is required")
	}
	pk, err := ParsePubKey(pubkey)
	if err != nil {
		return nil, "", fmt.Errorf("nip02: invalid pubkey: %w", err)
	}

	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{3},
		Authors: []nostr.PubKey{pk},
		Limit:   1,
	}

	best := selectLatestVerifiedMetadataEvent(
		pool.FetchMany(ctx2, relays, filter, nostr.SubscriptionOptions{}),
		pk,
		3,
	)
	if best == nil {
		return nil, "", fmt.Errorf("nip02: no contact list found for %s", pubkey)
	}

	contacts := decodeNIP02Contacts(*best)
	return contacts, best.ID.Hex(), nil
}

func decodeNIP02Contacts(ev nostr.Event) []NIP02Contact {
	contacts := make([]NIP02Contact, 0, len(ev.Tags))
	for _, tag := range ev.Tags {
		if len(tag) < 2 || tag[0] != "p" {
			continue
		}
		pk, err := ParsePubKey(tag[1])
		if err != nil {
			continue
		}
		c := NIP02Contact{PubKey: pk.Hex()}
		if len(tag) >= 3 {
			c.Relay = tag[2]
		}
		if len(tag) >= 4 {
			c.Petname = tag[3]
		}
		contacts = append(contacts, c)
	}
	return contacts
}

// ─── NIP-65 Self-Sync ────────────────────────────────────────────────────────

// NIP65SyncOptions configures the bidirectional NIP-65 relay list sync.
type NIP65SyncOptions struct {
	Keyer         nostr.Keyer
	Pool          *relaypool.Pool
	Relays        []string                   // bootstrap relays for initial fetch + subscription
	OnRelayUpdate func(read, write []string) // called when remote NIP-65 changes are detected
}

// NIP65SelfSync subscribes to the agent's own NIP-65 relay list and calls
// OnRelayUpdate when changes are detected from the network. This enables
// external clients to update the agent's relay configuration by publishing
// a new kind:10002 event.
func NIP65SelfSync(ctx context.Context, opts NIP65SyncOptions) error {
	if opts.Keyer == nil {
		return fmt.Errorf("nip65: keyer is required")
	}
	if opts.Pool == nil {
		return fmt.Errorf("nip65: pool is required")
	}

	pkCtx, pkCancel := context.WithTimeout(ctx, 10*time.Second)
	pk, err := opts.Keyer.GetPublicKey(pkCtx)
	pkCancel()
	if err != nil {
		return fmt.Errorf("nip65: get public key: %w", err)
	}

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{10002},
		Authors: []nostr.PubKey{pk},
	}

	go func() {
		events, eoseCh := opts.Pool.SubscribeManyNotifyEOSE(ctx, opts.Relays, filter, nostr.SubscriptionOptions{})
		runNIP65SelfSyncLoop(ctx, pk, events, eoseCh, opts.OnRelayUpdate)
	}()

	return nil
}

// ─── Startup Publisher ───────────────────────────────────────────────────────

// StartupListPublishOptions controls what lists are published at startup.
type StartupListPublishOptions struct {
	Keyer         nostr.Keyer
	Pool          *relaypool.Pool
	PublishRelays []string
	ReadRelays    []string
	WriteRelays   []string
	BothRelays    []string
	DMRelays      []string       // NIP-17 DM inbox relays (kind:10050); defaults to read+both relays if empty
	Contacts      []NIP02Contact // NIP-02 contact list (kind:3)
	// ForcePublish forces republishing even if a list already exists.
	ForcePublish bool
}

// PublishStartupLists publishes the agent's NIP-65 relay list (kind:10002)
// and NIP-02 contact list (kind:3) at startup if they don't already exist.
func PublishStartupLists(ctx context.Context, opts StartupListPublishOptions) error {
	if opts.Keyer == nil {
		return fmt.Errorf("startup lists: keyer is required")
	}
	if opts.Pool == nil {
		return fmt.Errorf("startup lists: pool is required")
	}
	if len(opts.PublishRelays) == 0 {
		return fmt.Errorf("startup lists: no publish relays")
	}

	pkCtx, pkCancel := context.WithTimeout(ctx, 10*time.Second)
	pk, err := opts.Keyer.GetPublicKey(pkCtx)
	pkCancel()
	if err != nil {
		return fmt.Errorf("startup lists: get public key: %w", err)
	}
	pubkey := pk.Hex()

	// ── NIP-65 relay list (kind:10002) ─────────────────────────────────────
	// Categorise relays: URLs appearing in both read and write lists become
	// "both" (unmarked tag per NIP-65), the rest keep their explicit marker.
	// This guarantees at least 1 of each type when the user configures both
	// read and write lists with overlapping entries.
	both, readOnly, writeOnly := categoriseRelays(opts.ReadRelays, opts.WriteRelays, opts.BothRelays)
	// If no explicit read/write/both are specified, treat all publish relays as both.
	if len(both) == 0 && len(readOnly) == 0 && len(writeOnly) == 0 {
		both = dedupeRelays(opts.PublishRelays)
	}

	publishNIP65 := opts.ForcePublish
	if !publishNIP65 {
		fetchCtx, fetchCancel := context.WithTimeout(ctx, 10*time.Second)
		_, fetchErr := FetchNIP65(fetchCtx, opts.Pool, opts.PublishRelays, pubkey)
		fetchCancel()
		if fetchErr != nil {
			publishNIP65 = true // no existing list found
		}
	}
	if publishNIP65 {
		pubCtx, pubCancel := context.WithTimeout(ctx, 15*time.Second)
		eventID, pubErr := PublishNIP65(pubCtx, opts.Pool, opts.Keyer, opts.PublishRelays, readOnly, writeOnly, both)
		pubCancel()
		if pubErr != nil {
			log.Printf("nip65: startup publish relay list failed: %v", pubErr)
		} else {
			log.Printf("nip65: published relay list (event=%s, read=%d, write=%d, both=%d)",
				eventID[:MinInt(12, len(eventID))], len(readOnly), len(writeOnly), len(both))
		}
	} else {
		log.Printf("nip65: relay list already exists for %s, skipping publish", pubkey[:MinInt(12, len(pubkey))])
	}

	// ── NIP-17 DM relay list (kind:10050) ──────────────────────────────────
	// Publishes the agent's preferred DM inbox relays so other clients know
	// where to send gift-wrapped messages.  Falls back to read relays.
	dmRelays := dedupeRelays(opts.DMRelays)
	if len(dmRelays) == 0 {
		// Default: use relays where we receive events (read + both).
		dmRelays = dedupeRelays(append(append([]string{}, opts.ReadRelays...), both...))
	}
	if len(dmRelays) > 0 {
		publishDM := opts.ForcePublish
		if !publishDM {
			fetchCtx, fetchCancel := context.WithTimeout(ctx, 10*time.Second)
			_, fetchErr := fetchKind10050(fetchCtx, opts.Pool, opts.PublishRelays, pk)
			fetchCancel()
			if fetchErr != nil {
				publishDM = true
			}
		}
		if publishDM {
			pubCtx, pubCancel := context.WithTimeout(ctx, 15*time.Second)
			eventID, pubErr := publishKind10050(pubCtx, opts.Pool, opts.Keyer, opts.PublishRelays, dmRelays)
			pubCancel()
			if pubErr != nil {
				log.Printf("nip17: startup publish DM relay list (kind:10050) failed: %v", pubErr)
			} else {
				log.Printf("nip17: published DM relay list (event=%s, relays=%d)",
					eventID[:MinInt(12, len(eventID))], len(dmRelays))
			}
		} else {
			log.Printf("nip17: DM relay list already exists for %s, skipping publish", pubkey[:MinInt(12, len(pubkey))])
		}
	}

	// ── NIP-02 contact list ────────────────────────────────────────────────
	if len(opts.Contacts) > 0 {
		publishNIP02 := opts.ForcePublish
		if !publishNIP02 {
			fetchCtx, fetchCancel := context.WithTimeout(ctx, 10*time.Second)
			_, _, fetchErr := FetchNIP02Contacts(fetchCtx, opts.Pool, opts.PublishRelays, pubkey)
			fetchCancel()
			if fetchErr != nil {
				publishNIP02 = true
			}
		}
		if publishNIP02 {
			pubCtx, pubCancel := context.WithTimeout(ctx, 15*time.Second)
			eventID, pubErr := PublishNIP02ContactList(pubCtx, opts.Pool, opts.Keyer, opts.PublishRelays, opts.Contacts)
			pubCancel()
			if pubErr != nil {
				log.Printf("nip02: startup publish contact list failed: %v", pubErr)
			} else {
				log.Printf("nip02: published contact list (event=%s, contacts=%d)",
					eventID[:MinInt(12, len(eventID))], len(opts.Contacts))
			}
		} else {
			log.Printf("nip02: contact list already exists for %s, skipping publish", pubkey[:MinInt(12, len(pubkey))])
		}
	}

	return nil
}

// dedupeRelays deduplicates and trims a relay URL slice.
func dedupeRelays(relays []string) []string {
	seen := make(map[string]struct{}, len(relays))
	out := make([]string, 0, len(relays))
	for _, r := range relays {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		lower := strings.ToLower(r)
		if _, ok := seen[lower]; ok {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// MergeRelayLists merges read and write relay lists into a single deduplicated list.
func MergeRelayLists(read, write []string) []string {
	seen := make(map[string]struct{}, len(read)+len(write))
	out := make([]string, 0, len(read)+len(write))
	add := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		key := strings.ToLower(r)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, r)
	}
	for _, r := range read {
		add(r)
	}
	for _, r := range write {
		add(r)
	}
	sort.Strings(out)
	return out
}

// categoriseRelays splits read and write relay lists into three categories:
// relays in both lists → "both" (no NIP-65 marker), read-only, write-only.
// Explicit bothRelays are always included in the "both" category.
func categoriseRelays(readRelays, writeRelays, bothRelays []string) (both, readOnly, writeOnly []string) {
	readSet := make(map[string]string) // lower → original
	for _, r := range readRelays {
		r = strings.TrimSpace(r)
		if r != "" {
			readSet[strings.ToLower(r)] = r
		}
	}
	writeSet := make(map[string]string)
	for _, r := range writeRelays {
		r = strings.TrimSpace(r)
		if r != "" {
			writeSet[strings.ToLower(r)] = r
		}
	}
	// Relays in both read and write → "both".
	bothSet := make(map[string]struct{})
	for lower, orig := range readSet {
		if _, inWrite := writeSet[lower]; inWrite {
			both = append(both, orig)
			bothSet[lower] = struct{}{}
		}
	}
	// Explicit both relays.
	for _, r := range bothRelays {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		lower := strings.ToLower(r)
		if _, ok := bothSet[lower]; !ok {
			both = append(both, r)
			bothSet[lower] = struct{}{}
		}
	}
	// Read-only: in read but not in both.
	for lower, orig := range readSet {
		if _, ok := bothSet[lower]; !ok {
			readOnly = append(readOnly, orig)
		}
	}
	// Write-only: in write but not in both.
	for lower, orig := range writeSet {
		if _, ok := bothSet[lower]; !ok {
			writeOnly = append(writeOnly, orig)
		}
	}
	both = dedupeRelays(both)
	readOnly = dedupeRelays(readOnly)
	writeOnly = dedupeRelays(writeOnly)
	return
}

// fetchKind10050 checks if a kind:10050 DM relay list exists for a pubkey.
func fetchKind10050(ctx context.Context, pool *relaypool.Pool, relays []string, pk nostr.PubKey) ([]string, error) {
	if pool == nil {
		return nil, fmt.Errorf("nip17: pool is required")
	}
	f := nostr.Filter{
		Kinds:   []nostr.Kind{10050},
		Authors: []nostr.PubKey{pk},
		Limit:   1,
	}
	best := selectLatestVerifiedMetadataEvent(
		pool.FetchMany(ctx, relays, f, nostr.SubscriptionOptions{}),
		pk,
		10050,
	)
	if best == nil {
		return nil, fmt.Errorf("no kind:10050 event found")
	}
	var out []string
	for _, tag := range best.Tags {
		if len(tag) >= 2 && tag[0] == "relay" {
			out = append(out, tag[1])
		}
	}
	return out, nil
}

// publishKind10050 publishes a NIP-17 DM relay list (kind:10050).
// Each relay is tagged as ["relay", url].
func publishKind10050(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, publishRelays, dmRelays []string) (string, error) {
	if pool == nil {
		return "", fmt.Errorf("nip17: pool is required")
	}
	if keyer == nil {
		return "", fmt.Errorf("nip17: keyer is required")
	}
	tags := nostr.Tags{}
	for _, r := range dmRelays {
		tags = append(tags, nostr.Tag{"relay", r})
	}
	evt := nostr.Event{
		Kind:      nostr.KindDMRelayList,
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   "",
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("nip17: sign kind:10050: %w", err)
	}
	published := 0
	var lastErr error
	for result := range pool.PublishMany(ctx, publishRelays, evt) {
		if result.Error == nil {
			published++
		} else {
			lastErr = fmt.Errorf("relay %s: %w", result.RelayURL, result.Error)
		}
	}
	if published == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("no relay accepted publish")
		}
		return "", lastErr
	}
	return evt.ID.Hex(), nil
}

// MinInt returns the smaller of a and b.
func MinInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
