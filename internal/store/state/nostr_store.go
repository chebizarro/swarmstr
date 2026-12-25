package state

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	nostr "fiatjaf.com/nostr"

	"metiq/internal/nostr/events"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

type NostrStore struct {
	pool   *relaypool.Pool
	relays []string
	keyer  nostr.Keyer
	pub    nostr.PubKey
}

var _ NostrStateStore = (*NostrStore)(nil)

func NewNostrStore(keyer nostr.Keyer, relays []string) (*NostrStore, error) {
	if len(relays) == 0 {
		return nil, fmt.Errorf("at least one relay is required")
	}
	if keyer == nil {
		return nil, fmt.Errorf("signing keyer is required")
	}
	pk, err := keyer.GetPublicKey(context.Background())
	if err != nil {
		return nil, fmt.Errorf("resolve signer pubkey: %w", err)
	}
	return &NostrStore{
		pool:   nostruntime.NewPoolNIP42(keyer),
		relays: relays,
		keyer:  keyer,
		pub:    pk,
	}, nil
}

func (s *NostrStore) Close() {
	s.pool.Close("state store closed")
}

func (s *NostrStore) GetLatestReplaceable(ctx context.Context, addr Address) (Event, error) {
	return s.latestReplaceable(ctx, addr, false)
}

func (s *NostrStore) latestReplaceable(ctx context.Context, addr Address, strict bool) (Event, error) {
	return s.latestReplaceableOn(ctx, addr, strict, s.relays)
}

func (s *NostrStore) latestReplaceableOn(ctx context.Context, addr Address, strict bool, relays []string) (Event, error) {
	author, err := s.addressAuthor(addr)
	if err != nil {
		return Event{}, err
	}
	if addr.DTag == "" {
		return Event{}, fmt.Errorf("address d tag is required")
	}

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{toNostrKind(addr.Kind)},
		Authors: []nostr.PubKey{author},
		Tags:    nostr.TagMap{"d": {addr.DTag}},
		Limit:   10,
	}

	var latest nostr.Event
	var latestState Event
	found := false
	receive := func(relayEvent nostr.RelayEvent) {
		evt := relayEvent.Event
		if !evt.CheckID() || !evt.VerifySignature() {
			return
		}
		if evt.Kind != toNostrKind(addr.Kind) || evt.PubKey != author {
			return
		}
		if !tagContainsValue(evt.Tags, "d", addr.DTag) {
			return
		}
		candidate := fromNostrEvent(evt)
		newer := isNewerEvent(candidate, latestState)
		if strict && candidate.CreatedAt == latestState.CreatedAt {
			newer = candidate.ID < latestState.ID
		}
		if !found || newer {
			latest = evt
			latestState = candidate
			found = true
		}
	}
	if strict {
		if err := s.pool.Backfill(ctx, relays, filter, receive); err != nil {
			return Event{}, err
		}
	} else {
		for relayEvent := range s.pool.FetchMany(ctx, relays, filter, nostr.SubscriptionOptions{}) {
			receive(relayEvent)
		}
	}
	if !found {
		return Event{}, ErrNotFound
	}
	return fromNostrEvent(latest), nil
}

func (s *NostrStore) PutReplaceable(ctx context.Context, addr Address, content string, extraTags [][]string) (Event, error) {
	evt, err := s.prepareReplaceable(ctx, addr, content, extraTags, time.Now().Unix())
	if err != nil {
		return Event{}, err
	}
	if err := publishAtLeastOnce(ctx, s.pool, s.relays, evt); err != nil {
		return Event{}, err
	}
	return fromNostrEvent(evt), nil
}

func (s *NostrStore) prepareSessionProjection(ctx context.Context, addr Address, content string, extraTags [][]string, createdAt int64) (Event, error) {
	evt, err := s.prepareReplaceable(ctx, addr, content, extraTags, createdAt)
	if err != nil {
		return Event{}, err
	}
	return fromNostrEvent(evt), nil
}

func (s *NostrStore) prepareReplaceable(ctx context.Context, addr Address, content string, extraTags [][]string, createdAt int64) (nostr.Event, error) {
	author, err := s.addressAuthor(addr)
	if err != nil {
		return nostr.Event{}, err
	}
	if author != s.pub {
		return nostr.Event{}, fmt.Errorf("cannot write replaceable event for foreign author %s", author.Hex())
	}
	if addr.DTag == "" {
		return nostr.Event{}, fmt.Errorf("address d tag is required")
	}

	tags := appendTags(extraTags, []string{"d", addr.DTag})
	evt := nostr.Event{
		Kind:      toNostrKind(addr.Kind),
		CreatedAt: nostr.Timestamp(createdAt),
		Tags:      toNostrTags(tags),
		Content:   content,
	}
	if err := s.keyer.SignEvent(ctx, &evt); err != nil {
		return nostr.Event{}, fmt.Errorf("sign replaceable event: %w", err)
	}
	return evt, nil
}

func (s *NostrStore) publishSessionProjection(ctx context.Context, row Event) error {
	return s.publishReplaceableProjection(ctx, row)
}

func (s *NostrStore) publishReplaceableProjection(ctx context.Context, row Event) error {
	evt := nostr.Event{PubKey: s.pub, Kind: toNostrKind(row.Kind), CreatedAt: nostr.Timestamp(row.CreatedAt), Tags: toNostrTags(row.Tags), Content: row.Content}
	evt.ID = evt.GetID()
	if evt.ID.Hex() != row.ID || row.PubKey != s.pub.Hex() {
		return fmt.Errorf("persisted projection identity mismatch")
	}
	if n, err := hex.Decode(evt.Sig[:], []byte(row.Sig)); err != nil || n != len(evt.Sig) {
		return fmt.Errorf("invalid persisted projection signature")
	}
	return publishProjection(ctx, s.pool, s.relays, evt, true)
}

func (s *NostrStore) PutAppend(ctx context.Context, addr Address, content string, extraTags [][]string) (Event, error) {
	author, err := s.addressAuthor(addr)
	if err != nil {
		return Event{}, err
	}
	if author != s.pub {
		return Event{}, fmt.Errorf("cannot append event for foreign author %s", author.Hex())
	}

	tags := append([][]string{}, extraTags...)
	if addr.DTag != "" {
		tags = appendTags(tags, []string{"ref", addr.DTag})
	}
	tags = appendTags(tags, []string{"metiq_nonce", fmt.Sprintf("%d", time.Now().UnixNano())})

	evt := nostr.Event{
		Kind:      toNostrKind(addr.Kind),
		CreatedAt: nostr.Now(),
		Tags:      toNostrTags(tags),
		Content:   content,
	}
	if err := s.keyer.SignEvent(ctx, &evt); err != nil {
		return Event{}, fmt.Errorf("sign append event: %w", err)
	}
	if err := publishAtLeastOnce(ctx, s.pool, s.relays, evt); err != nil {
		return Event{}, err
	}
	return fromNostrEvent(evt), nil
}

func (s *NostrStore) ListByTag(ctx context.Context, kind events.Kind, tagName, tagValue string, limit int) ([]Event, error) {
	page, err := s.listByTagPage(ctx, kind, "", tagName, tagValue, limit, nil)
	if err != nil {
		return nil, err
	}
	return page.Events, nil
}

func (s *NostrStore) ListByTagForAuthor(ctx context.Context, kind events.Kind, authorPubKey, tagName, tagValue string, limit int) ([]Event, error) {
	page, err := s.listByTagPage(ctx, kind, authorPubKey, tagName, tagValue, limit, nil)
	if err != nil {
		return nil, err
	}
	return page.Events, nil
}

func (s *NostrStore) ListByTagPage(ctx context.Context, kind events.Kind, tagName, tagValue string, limit int, cursor *EventPageCursor) (EventPage, error) {
	return s.listByTagPage(ctx, kind, "", tagName, tagValue, limit, cursor)
}

func (s *NostrStore) ListByTagForAuthorPage(ctx context.Context, kind events.Kind, authorPubKey, tagName, tagValue string, limit int, cursor *EventPageCursor) (EventPage, error) {
	return s.listByTagPage(ctx, kind, authorPubKey, tagName, tagValue, limit, cursor)
}

func (s *NostrStore) listByTagPage(ctx context.Context, kind events.Kind, authorPubKey, tagName, tagValue string, limit int, cursor *EventPageCursor) (EventPage, error) {
	if tagName == "" || tagValue == "" {
		return EventPage{}, fmt.Errorf("tag name and value are required")
	}
	if limit <= 0 {
		limit = 100
	}
	fetchLimit := limit + 1
	if cursor != nil {
		fetchLimit += len(cursor.SkipIDs)
	}

	filter := nostr.Filter{
		Kinds: []nostr.Kind{toNostrKind(kind)},
		Tags:  nostr.TagMap{tagName: {tagValue}},
		Limit: fetchLimit,
	}
	if cursor != nil && cursor.Until > 0 {
		filter.Until = nostr.Timestamp(cursor.Until)
	}
	var author nostr.PubKey
	var hasAuthor bool
	if authorPubKey != "" {
		parsed, err := nostruntime.ParsePubKey(authorPubKey)
		if err != nil {
			return EventPage{}, err
		}
		author = parsed
		hasAuthor = true
		filter.Authors = []nostr.PubKey{author}
	}

	received := map[string]struct{}{}
	receivedCount := 0
	seen := map[string]struct{}{}
	res := make([]Event, 0, limit)
	for relayEvent := range s.pool.FetchMany(ctx, s.relays, filter, nostr.SubscriptionOptions{}) {
		evt := relayEvent.Event
		id := evt.ID.Hex()
		if _, ok := received[id]; !ok {
			received[id] = struct{}{}
			receivedCount++
		}
		if !evt.CheckID() || !evt.VerifySignature() {
			continue
		}
		if evt.Kind != toNostrKind(kind) || !tagContainsValue(evt.Tags, tagName, tagValue) {
			continue
		}
		if hasAuthor && evt.PubKey != author {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		res = append(res, fromNostrEvent(evt))
	}

	sortEventsNewestFirst(res)
	filtered := filterEventsForPage(res, cursor)
	hasMore := len(filtered) > limit || receivedCount == fetchLimit
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	page := EventPage{Events: filtered}
	if hasMore && len(filtered) > 0 {
		page.NextCursor = nextCursorForPage(cursor, filtered)
	}
	return page, nil
}

func (s *NostrStore) addressAuthor(addr Address) (nostr.PubKey, error) {
	if addr.PubKey == "" {
		return s.pub, nil
	}
	return nostruntime.ParsePubKey(addr.PubKey)
}

func publishAtLeastOnce(ctx context.Context, pool *relaypool.Pool, relays []string, evt nostr.Event) error {
	return publishProjection(ctx, pool, relays, evt, false)
}

func publishProjection(ctx context.Context, pool *relaypool.Pool, relays []string, evt nostr.Event, replay bool) error {
	published := false
	var lastErr error
	for result := range pool.PublishMany(ctx, relays, evt) {
		if result.Error == nil || replay && strings.HasPrefix(result.Message, "duplicate:") {
			published = true
			continue
		}
		lastErr = fmt.Errorf("relay %s: %w", result.RelayURL, result.Error)
	}
	if published {
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no relay accepted publish")
	}
	return lastErr
}

func fromNostrEvent(evt nostr.Event) Event {
	tags := make([][]string, 0, len(evt.Tags))
	for _, tag := range evt.Tags {
		cloned := make([]string, len(tag))
		copy(cloned, tag)
		tags = append(tags, cloned)
	}

	return Event{
		ID:        evt.ID.Hex(),
		PubKey:    evt.PubKey.Hex(),
		Kind:      toSwarmKind(evt.Kind),
		CreatedAt: int64(evt.CreatedAt),
		Tags:      tags,
		Content:   evt.Content,
		Sig:       nostr.HexEncodeToString(evt.Sig[:]),
	}
}

func toNostrTags(tags [][]string) nostr.Tags {
	res := make(nostr.Tags, 0, len(tags))
	for _, t := range tags {
		if len(t) == 0 {
			continue
		}
		cloned := make([]string, len(t))
		copy(cloned, t)
		res = append(res, cloned)
	}
	return res
}

func appendTags(tags [][]string, tag []string) [][]string {
	res := append([][]string{}, tags...)
	res = append(res, append([]string{}, tag...))
	return res
}

func tagContainsValue(tags nostr.Tags, name string, value string) bool {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == name && tag[1] == value {
			return true
		}
	}
	return false
}

func toNostrKind(kind events.Kind) nostr.Kind {
	return nostr.Kind(kind)
}

func toSwarmKind(kind nostr.Kind) events.Kind {
	return events.Kind(kind)
}

func (s *NostrStore) backfillTaskDocuments(ctx context.Context, receive func(Event)) error {
	f := nostr.Filter{
		Kinds:   []nostr.Kind{toNostrKind(events.KindAppData)},
		Authors: []nostr.PubKey{s.pub},
		Tags:    nostr.TagMap{"t": {"task", "task_run", "plan"}},
	}
	return s.pool.Backfill(ctx, s.relays, f, func(row nostr.RelayEvent) {
		if s.validTaskEvent(row.Event) {
			receive(fromNostrEvent(row.Event))
		}
	})
}

func (s *NostrStore) validTaskEvent(e nostr.Event) bool {
	return e.PubKey == s.pub && e.Kind == toNostrKind(events.KindAppData) && e.CreatedAt > 0 &&
		e.CreatedAt <= nostr.Timestamp(time.Now().Add(10*time.Minute).Unix()) && e.CheckID() && e.VerifySignature()
}

func (s *NostrStore) watchTaskDocuments(ctx context.Context, apply func(context.Context, Event) error, report func(error)) {
	filter := nostr.Filter{Kinds: []nostr.Kind{toNostrKind(events.KindAppData)}, Authors: []nostr.PubKey{s.pub}, Tags: nostr.TagMap{"t": {"task"}}}
	var workers sync.WaitGroup
	for _, relay := range s.relays {
		workers.Go(func() {
			snapshot := taskRelaySnapshot{apply: func(e Event) {
				if err := apply(ctx, e); err != nil && ctx.Err() == nil {
					report(fmt.Errorf("apply task event %s: %w", e.ID, err))
				}
			}}
			s.pool.WatchRelaySnapshot(ctx, relay, filter, snapshot.begin, func(e nostr.Event) {
				if s.validTaskEvent(e) {
					snapshot.accept(fromNostrEvent(e))
				}
			}, func() { snapshot.finish(ctx) }, func(rc relaypool.RelayClosed) { report(fmt.Errorf("task subscription %s: %w", relay, rc.Err)) })
		})
	}
	workers.Wait()
}

// taskRelaySnapshot belongs to one subscription goroutine. A new REQ
// discards an incomplete snapshot. Nil pending means EOSE has been handled.
type taskRelaySnapshot struct {
	pending map[string]Event
	apply   func(Event)
}

func (s *taskRelaySnapshot) begin() { s.pending = make(map[string]Event) }

func (s *taskRelaySnapshot) accept(e Event) {
	if s.pending != nil {
		s.pending[e.ID] = e
		return
	}
	s.apply(e)
}

func (s *taskRelaySnapshot) finish(ctx context.Context) {
	// Relays normally return one winner per address. Order any extras
	// newest-first; the authority ignores echoes, duplicates and losers.
	snapshot := make([]Event, 0, len(s.pending))
	for _, e := range s.pending {
		snapshot = append(snapshot, e)
	}
	s.pending = nil
	sort.Slice(snapshot, func(i, j int) bool {
		if snapshot[i].CreatedAt != snapshot[j].CreatedAt {
			return snapshot[i].CreatedAt > snapshot[j].CreatedAt
		}
		return snapshot[i].ID < snapshot[j].ID
	})
	for _, e := range snapshot {
		if ctx.Err() != nil {
			return
		}
		s.apply(e)
	}
}

func (s *NostrStore) prepareTaskProjection(ctx context.Context, task TaskSpec, payload string, created int64) (Event, error) {
	address := Address{Kind: events.KindAppData, PubKey: s.pub.Hex(), DTag: "metiq:task:" + task.TaskID}
	evt, err := s.prepareReplaceable(ctx, address, payload, taskDocTags(task), created)
	if err != nil {
		return Event{}, err
	}
	return fromNostrEvent(evt), nil
}

func (s *NostrStore) publishTaskProjection(ctx context.Context, e Event) error {
	return s.publishReplaceableProjection(ctx, e)
}
