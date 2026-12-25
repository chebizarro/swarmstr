package runtime

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip04"

	metricspkg "metiq/internal/metrics"

	"metiq/internal/nostr/relaypool"
)

var (
	ErrInvalidPadding      = errors.New("invalid padding")
	ErrInvalidPlaintext    = errors.New("invalid plaintext")
	ErrLegacyNIP04Disabled = errors.New("legacy NIP-04 compatibility is disabled")
)

// PublishedNostrMessage identifies a signed Nostr event accepted for delivery.
// For NIP-17 this is the inner rumor ID; relay URLs identify the wrap targets.
type PublishedNostrMessage struct {
	EventID    string
	RelayURLs  []string
	Kind       nostr.Kind
	PubKey     string
	Scheme     string
	Recipients []string
}

type InboundDM struct {
	EventID    string
	FromPubKey string
	Text       string
	RelayURL   string
	CreatedAt  int64
	Scheme     string
	// Kind and Tags preserve the decrypted rumor wire format for NIP-17
	// file messages, reactions, and deletion requests. They are zero/nil for
	// transports that do not expose a Nostr rumor.
	Kind       nostr.Kind
	Tags       nostr.Tags
	Recipients []string
	Subject    string
	ReplyTo    string
	Reply      func(ctx context.Context, text string) error
	// ReplyWithReceipt is set by Nostr transports that can expose the signed
	// message/rumor identity. Callers may persist it for later NIP-09/NIP-25 actions.
	ReplyWithReceipt func(ctx context.Context, text string) (PublishedNostrMessage, error)
}

// NIP04Decrypter is an optional extension of nostr.Keyer for signers that
// support NIP-04 (kind:4) AES-CBC decryption in addition to NIP-44.
// DMBus checks for this interface at runtime and uses it when available;
// without it the bus can subscribe and sign AUTH but cannot decrypt kind:4 DMs.
type NIP04Decrypter interface {
	nostr.Keyer
	DecryptNIP04(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error)
}

type DMBusOptions struct {
	// LegacyCompatibility must be explicitly enabled because NIP-04 is deprecated.
	LegacyCompatibility bool
	PrivateKey          string
	// Keyer is an optional pre-built nostr.Keyer (e.g. a NIP-46 BunkerSigner).
	// When set, it is used for NIP-42 AUTH signing. PrivateKey is still needed
	// for NIP-04 encryption/decryption (which requires a raw secret key).
	Keyer                  nostr.Keyer
	Hub                    *NostrHub
	Relays                 []string
	SinceUnix              int64
	OnMessage              func(context.Context, InboundDM) error
	OnError                func(error)
	OnReceiveHealthChanged func()
	SeenCap                int
	WorkerCount            int
	QueueSize              int
	ReplayWindow           time.Duration
}

type DMBus struct {
	pool     *relaypool.Pool
	hub      *NostrHub
	ownsPool bool
	// authKeyer is used for NIP-42 relay AUTH signing (PoolOptsNIP42).
	authKeyer nostr.Keyer
	// signKeyer is used to sign DM events (kind:4).
	signKeyer nostr.Keyer
	// nip04Keyer is used for NIP-04 encryption/decryption when a raw secret key
	// is available locally.
	nip04Keyer    nip04KeyerAdapter
	hasNIP04Key   bool
	relays        []string
	relaysMu      sync.RWMutex
	public        nostr.PubKey
	onMessage     func(context.Context, InboundDM) error
	onError       func(error)
	health        *RelayHealthTracker
	subHealth     *SubHealthTracker
	receiveHealth dmReceiveHealth
	replayWindow  time.Duration

	seenMu   sync.Mutex
	seenSet  map[string]struct{}
	seenList []string
	seenCap  int

	messageQueue chan InboundDM
	rebindCh     chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// testDMRelaySubscribe is an unexported seam used by runtime tests to drive
	// relay EVENT/EOSE/CLOSED signals without opening websocket relays.
	testDMRelaySubscribe func(ctx context.Context, relayURL string, filter nostr.Filter, generation int, emitEvent func(nostr.RelayEvent) bool, emitEOSE func(dmRelayEOSE), emitClosed func(dmRelayClose))
	testAfterDMEOSE      func(relayURL string)
}

func (b *DMBus) nip04EncryptKeyer() nostr.Keyer {
	if b.hasNIP04Key {
		return b.nip04Keyer
	}
	return b.signKeyer
}

// Deprecated: use maxNIP04OutboundPlaintextRunes from dm_text.go.
// Kept for backward compatibility with chunkNIP04DMText.
const maxDMPlaintextRunes = maxNIP04OutboundPlaintextRunes

func StartDMBus(parent context.Context, opts DMBusOptions) (*DMBus, error) {
	if !opts.LegacyCompatibility {
		return nil, ErrLegacyNIP04Disabled
	}
	initialRelays := sanitizeRelayList(opts.Relays)
	if len(initialRelays) == 0 {
		return nil, fmt.Errorf("at least one relay is required")
	}
	if opts.PrivateKey == "" && opts.Keyer == nil {
		return nil, fmt.Errorf("private key is required (NIP-04 requires raw secret key)")
	}

	// NIP-04 always requires a raw secret key for shared-secret computation.
	// If only a Keyer is provided (e.g. bunker mode), callers should use NIP17Bus instead.
	var sk nostr.SecretKey
	var authKeyer nostr.Keyer
	var signKeyer nostr.Keyer
	var nip04Key nip04KeyerAdapter
	var hasNIP04Key bool
	var public nostr.PubKey
	if opts.PrivateKey != "" {
		var err error
		sk, err = ParseSecretKey(opts.PrivateKey)
		if err != nil {
			return nil, err
		}
		public = sk.Public()

		nip04Key = newNIP04KeyerAdapter(sk)
		hasNIP04Key = true

		// If the caller provided a Keyer (e.g. bunker mode), use it for signing and
		// NIP-42 AUTH *only if* it matches the raw private key's identity.
		// Encryption/decryption always uses the local NIP-04 key.
		if opts.Keyer != nil {
			pk2, err := opts.Keyer.GetPublicKey(parent)
			if err != nil {
				return nil, fmt.Errorf("dm bus: get public key from keyer: %w", err)
			}
			if pk2 != public {
				return nil, fmt.Errorf("dm bus: provided keyer pubkey does not match private key pubkey")
			}
			authKeyer = opts.Keyer
			signKeyer = opts.Keyer
		} else {
			authKeyer = nip04Key
			signKeyer = nip04Key
		}
	} else {
		// Keyer-only mode requires explicit NIP-04 support for inbound decrypt and
		// outbound encrypt. This matters for bunker/remote signers, where raw key
		// access is unavailable.
		authKeyer = opts.Keyer
		signKeyer = opts.Keyer
		if _, ok := opts.Keyer.(NIP04Decrypter); !ok {
			return nil, fmt.Errorf("dm bus: provided keyer does not support NIP-04 decrypt")
		}
		if _, ok := opts.Keyer.(NIP04Encrypter); !ok {
			return nil, fmt.Errorf("dm bus: provided keyer does not support NIP-04 encrypt")
		}
		pk, err := authKeyer.GetPublicKey(parent)
		if err != nil {
			return nil, fmt.Errorf("dm bus: get public key from keyer: %w", err)
		}
		public = pk
	}

	since := opts.SinceUnix
	if since <= 0 {
		since = ResubscribeSince(DMReplayWindowDefault)
	}
	workerCount := max(opts.WorkerCount, 4)
	queueSize := max(opts.QueueSize, 256)
	replayWindow := opts.ReplayWindow
	if replayWindow <= 0 {
		replayWindow = DMReplayWindowDefault
	}

	health := NewRelayHealthTracker()
	health.Seed(initialRelays)
	pool := NewPoolNIP42(authKeyer)
	ownsPool := true
	if opts.Hub != nil {
		if opts.Hub.PubKey() != public {
			return nil, fmt.Errorf("dm bus: hub pubkey does not match bus pubkey")
		}
		pool = opts.Hub.Pool()
		ownsPool = false
	}
	ctx, cancel := context.WithCancel(parent)
	bus := &DMBus{
		authKeyer:     authKeyer,
		signKeyer:     signKeyer,
		nip04Keyer:    nip04Key,
		hasNIP04Key:   hasNIP04Key,
		pool:          pool,
		hub:           opts.Hub,
		ownsPool:      ownsPool,
		relays:        initialRelays,
		public:        public,
		onMessage:     opts.OnMessage,
		health:        health,
		onError:       opts.OnError,
		receiveHealth: dmReceiveHealth{changed: opts.OnReceiveHealthChanged},
		replayWindow:  replayWindow,
		seenSet:       make(map[string]struct{}),
		seenCap:       max(opts.SeenCap, 10_000),
		messageQueue:  make(chan InboundDM, queueSize),
		rebindCh:      make(chan struct{}, 1),
		ctx:           ctx,
		cancel:        cancel,
	}

	if bus.onMessage != nil {
		for i := 0; i < workerCount; i++ {
			bus.wg.Add(1)
			go func() {
				defer bus.wg.Done()
				for msg := range bus.messageQueue {
					if err := bus.onMessage(bus.ctx, msg); err != nil {
						metricspkg.RecordHandlerFailure("dm")
						bus.emitErr(fmt.Errorf("on message handler: %w", err))
					}
				}
			}()
		}
	}

	bus.subHealth = NewSubHealthTracker("dm")
	bus.subHealth.RecordReconnect()
	bus.wg.Add(1)
	go bus.subscriptionLoop(since)

	return bus, nil
}

func (b *DMBus) PublicKey() string {
	return b.public.Hex()
}

func (b *DMBus) Close() {
	if b == nil {
		return
	}
	if b.cancel != nil {
		b.cancel()
	}
	if b.ownsPool && b.pool != nil {
		b.pool.Close("dm bus closed")
	}
	b.wg.Wait()
}

func (b *DMBus) SendDM(ctx context.Context, toPubKey string, text string) (err error) {
	defer func() {
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		metricspkg.RecordPublishOutcome("nip04", outcome)
	}()

	pk, err := ParsePubKey(toPubKey)
	if err != nil {
		return err
	}
	// Auto-chunk long messages to stay under relay limits
	chunks := chunkNIP04DMText(text)
	if len(chunks) == 0 {
		return fmt.Errorf("dm text is empty")
	}
	for _, chunk := range chunks {
		chunk, err = sanitizeDMText(chunk)
		if err != nil {
			return err
		}
		_, err = publishEncryptedDMWithRetry(ctx, b.pool, b.signKeyer, b.nip04EncryptKeyer(), b.currentRelays(), pk, chunk, b.health)
		if err != nil {
			return err
		}
	}
	return nil
}

// SendDMWithScheme sends a DM using an explicit encryption scheme request.
// DMBus only supports nip04; auto/empty resolves to nip04.
func (b *DMBus) SendDMWithScheme(ctx context.Context, toPubKey string, text string, scheme string) error {
	s := strings.ToLower(strings.TrimSpace(scheme))
	switch s {
	case "", "auto", "nip04", "nip-04":
		return b.SendDM(ctx, toPubKey, text)
	default:
		return fmt.Errorf("dm scheme %q not supported by NIP-04 transport", scheme)
	}
}

func (b *DMBus) SetRelays(relays []string) error {
	next := sanitizeRelayList(relays)
	b.relaysMu.Lock()
	b.relays = next
	b.relaysMu.Unlock()
	if b.health != nil {
		b.health.Seed(next)
	}
	b.requestRebind()
	return nil
}

// HealthSnapshot returns a point-in-time view of the DM subscription's health.
func (b *DMBus) HealthSnapshot() SubHealthSnapshot {
	rw := b.replayWindow
	if rw <= 0 {
		rw = DMReplayWindowDefault
	}
	if b.subHealth == nil {
		return SubHealthSnapshot{Label: "dm", BoundRelays: b.currentRelays(), ReplayWindowMS: int64(rw / time.Millisecond)}
	}
	return b.subHealth.Snapshot(b.currentRelays(), rw)
}

func (b *DMBus) Relays() []string {
	return b.currentRelays()
}

func SendDMOnce(ctx context.Context, privateKey string, relays []string, toPubKey string, text string) (string, error) {
	if len(relays) == 0 {
		return "", fmt.Errorf("at least one relay is required")
	}

	sk, err := ParseSecretKey(privateKey)
	if err != nil {
		return "", err
	}
	pk, err := ParsePubKey(toPubKey)
	if err != nil {
		return "", err
	}

	// Build a NIP-04-capable keyer from the raw secret key so that
	// publishEncryptedDM can use the unified keyer interface.
	onceKS := newNIP04KeyerAdapter(sk)
	pool := NewPoolNIP42(onceKS)
	defer pool.Close("send once finished")
	return publishEncryptedDMWithRetry(ctx, pool, onceKS, onceKS, relays, pk, text, nil)
}

// nip04KeyerAdapter wraps a raw secret key as a nostr.Keyer that also
// implements NIP04Decrypter and NIP04Encrypter.  Used internally when a
// raw private key (e.g. from SendDMOnce or legacy DMBusOptions.PrivateKey)
// must satisfy the unified keyer interface without importing the config package.
type nip04KeyerAdapter struct {
	keyer.KeySigner
	sk nostr.SecretKey
}

func newNIP04KeyerAdapter(sk nostr.SecretKey) nip04KeyerAdapter {
	return nip04KeyerAdapter{KeySigner: keyer.NewPlainKeySigner([32]byte(sk)), sk: sk}
}

func (a nip04KeyerAdapter) DecryptNIP04(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return a.Nip04Decrypt(ctx, ciphertext, sender)
}

func (a nip04KeyerAdapter) Nip04Decrypt(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return decryptNIP04(a.sk, sender, ciphertext)
}

func (a nip04KeyerAdapter) EncryptNIP04(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return a.Nip04Encrypt(ctx, plaintext, recipient)
}

func (a nip04KeyerAdapter) Nip04Encrypt(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return encryptNIP04(a.sk, recipient, plaintext)
}

func (b *DMBus) handleInbound(re nostr.RelayEvent) {
	if re.Relay == nil {
		b.emitErr(fmt.Errorf("received relay event without relay context"))
		return
	}
	if re.Event.Kind != nostr.KindEncryptedDirectMessage {
		return
	}
	if re.Event.PubKey == b.public {
		return
	}
	eventID := re.Event.ID.Hex()
	if !re.Event.CheckID() || !re.Event.VerifySignature() {
		if b.markSeen(eventID) {
			return
		}
		b.emitErr(fmt.Errorf("rejected invalid event from relay=%s", re.Relay.URL))
		return
	}
	now := time.Now()
	if timestampTooFarFuture(int64(re.Event.CreatedAt), now, inboundEventMaxFutureSkew) {
		if b.markSeen(eventID) {
			return
		}
		b.emitErr(fmt.Errorf("rejected future dm event relay=%s", re.Relay.URL))
		return
	}
	if b.replayWindow > 0 {
		if timestampTooOld(int64(re.Event.CreatedAt), now, b.replayWindow) {
			// Too old/replayed; drop after signature validation.
			b.markSeen(eventID)
			return
		}
	}
	if !re.Event.Tags.ContainsAny("p", []string{b.public.Hex()}) {
		return
	}
	if b.subHealth != nil {
		b.subHealth.RecordEvent()
	}

	if b.markSeen(eventID) {
		return
	}

	dec, ok := b.nip04EncryptKeyer().(NIP04Decrypter)
	if !ok {
		b.emitErr(fmt.Errorf("decrypt dm %s: keyer does not support NIP-04; use a local key signer", eventID))
		return
	}
	decryptCtx, decryptCancel := context.WithTimeout(b.ctx, 10*time.Second)
	plaintext, err := dec.DecryptNIP04(decryptCtx, re.Event.Content, re.Event.PubKey)
	decryptCancel()
	if err != nil {
		b.emitErr(fmt.Errorf("decrypt dm %s: %w", eventID, err))
		return
	}
	plaintext, err = sanitizeDMText(plaintext)
	if err != nil {
		b.emitErr(fmt.Errorf("reject dm %s: %w", eventID, err))
		return
	}
	if b.onMessage == nil {
		return
	}

	if b.health != nil {
		b.health.RecordSuccess(re.Relay.URL)
	}

	msg := InboundDM{
		EventID:    eventID,
		FromPubKey: re.Event.PubKey.Hex(),
		Text:       plaintext,
		RelayURL:   re.Relay.URL,
		CreatedAt:  int64(re.Event.CreatedAt),
		Scheme:     "nip04",
		Reply: func(ctx context.Context, text string) error {
			// Auto-chunk long replies to stay under relay limits
			chunks := chunkNIP04DMText(text)
			if len(chunks) == 0 {
				return fmt.Errorf("dm text is empty")
			}
			for _, chunk := range chunks {
				chunk, err = sanitizeDMText(chunk)
				if err != nil {
					return err
				}
				_, err := publishEncryptedDMWithRetry(ctx, b.pool, b.signKeyer, b.nip04EncryptKeyer(), b.currentRelays(), re.Event.PubKey, chunk, b.health)
				if err != nil {
					return err
				}
			}
			return nil
		},
	}

	select {
	case b.messageQueue <- msg:
	case <-b.ctx.Done():
	case <-time.After(2 * time.Second):
		b.emitErr(fmt.Errorf("dropped dm event=%s due to full queue", eventID))
	}
}

func (b *DMBus) requestRebind() {
	select {
	case b.rebindCh <- struct{}{}:
	default:
	}
}

func (b *DMBus) resubscribeSinceUnix() int64 {
	if b.replayWindow > 0 {
		return ResubscribeSince(b.replayWindow)
	}
	return ResubscribeSince(DMReplayWindowDefault)
}

func (b *DMBus) subscriptionLoop(initialSince int64) {
	defer b.wg.Done()
	defer close(b.messageQueue)
	since := initialSince
	for {
		if b.ctx.Err() != nil {
			return
		}
		restart := b.runSubscription(since)
		if b.ctx.Err() != nil {
			return
		}
		if b.subHealth != nil {
			b.subHealth.RecordReconnect()
		}
		since = b.resubscribeSinceUnix()
		if !restart {
			select {
			case <-b.ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
}

// ReceiveHealth reflects the active subscriptions, not the configured relay list.
func (b *DMBus) ReceiveHealth() string { return b.receiveHealth.Read() }

func (b *DMBus) runSubscription(since int64) bool {
	defer b.receiveHealth.update(b.ctx, "", "")
	filter := b.dmFilter(since)
	if b.hub != nil {
		return b.runHubSubscription(filter)
	}
	return b.runPoolSubscription(filter)
}

type dmRelayClose struct {
	// relayURL is the configured relay key used for generation tracking and retries.
	relayURL string
	// reportedRelayURL is the relay URL surfaced by the transport, when available.
	// It may differ in formatting from relayURL; generation checks must use relayURL.
	reportedRelayURL string
	reason           string
	generation       int
	handledAuth      bool
}

type dmRelayEOSE struct {
	relayURL   string
	generation int
}

type dmRelayRetry struct {
	relayURL   string
	generation int
}

func (b *DMBus) dmFilter(since int64) nostr.Filter {
	return nostr.Filter{
		Kinds: []nostr.Kind{nostr.KindEncryptedDirectMessage},
		Tags:  nostr.TagMap{"p": {b.public.Hex()}},
		Since: nostr.Timestamp(since),
	}
}

func (b *DMBus) dmSubID(relay string, generation int) string {
	return fmt.Sprintf("dm-bus:%s:%d", strings.TrimSpace(relay), generation)
}

func (b *DMBus) runPoolSubscription(filter nostr.Filter) bool {
	subCtx, cancel := context.WithCancel(b.ctx)
	defer cancel()

	relays := b.currentRelays()
	if len(relays) == 0 {
		select {
		case <-b.ctx.Done():
			return true
		case <-b.rebindCh:
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}

	queueCap := max(len(relays)*2, 8)
	eventsCh := make(chan nostr.RelayEvent, queueCap)
	closedCh := make(chan dmRelayClose, queueCap)
	eoseCh := make(chan dmRelayEOSE, queueCap)
	resubscribeCh := make(chan dmRelayRetry, queueCap)
	pending := map[string]int{}
	generation := map[string]int{}

	nextGeneration := func(relay string) int {
		relay = strings.TrimSpace(relay)
		generation[relay]++
		return generation[relay]
	}

	sendClosed := func(close dmRelayClose) {
		select {
		case closedCh <- close:
		case <-subCtx.Done():
		}
	}
	sendEOSE := func(eose dmRelayEOSE) {
		select {
		case eoseCh <- eose:
		case <-subCtx.Done():
		}
	}
	sendEvent := func(re nostr.RelayEvent) bool {
		select {
		case eventsCh <- re:
			return true
		case <-subCtx.Done():
			return false
		}
	}

	subscribeRelay := func(relay string, filter nostr.Filter, gen int) {
		relayKey := strings.TrimSpace(relay)
		if relayKey == "" {
			return
		}
		if b.testDMRelaySubscribe != nil {
			go b.testDMRelaySubscribe(subCtx, relayKey, filter, gen, sendEvent, sendEOSE, sendClosed)
			return
		}
		go b.runDMRelaySubscription(subCtx, relayKey, filter, gen, sendEvent, sendEOSE, sendClosed)
	}

	scheduleResubscribe := func(relay string, gen int) {
		relay = strings.TrimSpace(relay)
		if relay == "" {
			return
		}
		if pendingGen, ok := pending[relay]; ok && pendingGen >= gen {
			return
		}
		pending[relay] = gen
		go func(relay string, gen int) {
			for {
				if subCtx.Err() != nil {
					return
				}
				if b.health == nil || b.health.Allowed(relay, time.Now()) {
					break
				}
				wait := b.health.NextAllowedIn(relay, time.Now())
				if wait <= 0 {
					break
				}
				select {
				case <-subCtx.Done():
					return
				case <-time.After(wait):
				}
			}
			select {
			case <-subCtx.Done():
			case resubscribeCh <- dmRelayRetry{relayURL: relay, generation: gen}:
			}
		}(relay, gen)
	}

	for _, relay := range relays {
		gen := nextGeneration(relay)
		subscribeRelay(relay, filter, gen)
	}

	for {
		select {
		case <-b.ctx.Done():
			return true
		case <-b.rebindCh:
			return true
		case re := <-eventsCh:
			b.handleInbound(re)
		case eose := <-eoseCh:
			relay := strings.TrimSpace(eose.relayURL)
			if relay == "" || generation[relay] != eose.generation {
				continue
			}
			b.handleDMRelayEOSE(relay)
		case closed := <-closedCh:
			relay, schedule, terminal := b.processDMRelayClose(generation, closed)
			if terminal {
				return false
			}
			if schedule {
				scheduleResubscribe(relay, closed.generation)
			}
		case retry := <-resubscribeCh:
			relay := strings.TrimSpace(retry.relayURL)
			if relay == "" {
				continue
			}
			if pending[relay] != retry.generation {
				continue
			}
			delete(pending, relay)
			if !containsRelay(b.currentRelays(), relay) {
				continue
			}
			gen := nextGeneration(relay)
			resubscribeFilter := b.dmFilter(b.resubscribeSinceUnix())
			if b.subHealth != nil {
				b.subHealth.RecordReconnect()
			}
			subscribeRelay(relay, resubscribeFilter, gen)
		}
	}
}

func (b *DMBus) runDMRelaySubscription(ctx context.Context, relayURL string, filter nostr.Filter, generation int, emitEvent func(nostr.RelayEvent) bool, emitEOSE func(dmRelayEOSE), emitClosed func(dmRelayClose)) {
	b.receiveHealth.update(ctx, relayURL, "connecting")
	sub := b.pool.SubscribeRelayWithHealth(ctx, relayURL, filter, func(health relaypool.SubscriptionHealth) {
		b.receiveHealth.update(ctx, relayURL, string(health))
	})
	defer sub.Unsub()

	eose := sub.EndOfStoredEvents
	for {
		select {
		case <-ctx.Done():
			sub.Unsub()
			return
		case evt, ok := <-sub.Events:
			if !ok {
				emitClosed(dmRelayClose{relayURL: relayURL, reason: "event stream ended", generation: generation})
				return
			}
			if !emitEvent(nostr.RelayEvent{Event: evt, Relay: &nostr.Relay{URL: relayURL}}) {
				sub.Unsub()
				return
			}
		case <-eose:
			emitEOSE(dmRelayEOSE{relayURL: relayURL, generation: generation})
			eose = nil
		case reason := <-sub.ClosedReason:
			emitClosed(dmRelayClose{relayURL: relayURL, reason: reason, generation: generation})
			return
		}
	}
}

func (b *DMBus) handleDMRelayEOSE(relayURL string) {
	if b.health != nil {
		b.health.RecordSuccess(relayURL)
	}
	if b.testAfterDMEOSE != nil {
		b.testAfterDMEOSE(relayURL)
	}
}

func (b *DMBus) handleDMRelayClose(relayURL string, reason string, handledAuth bool) bool {
	if handledAuth {
		return false
	}
	if b.health != nil {
		b.health.RecordFailure(relayURL)
	}
	if b.subHealth != nil {
		b.subHealth.RecordClosed(relayURL, reason)
	}
	b.emitErr(fmt.Errorf("dm subscription closed relay=%s reason=%s", relayURL, reason))
	return true
}

func (b *DMBus) processDMRelayClose(generation map[string]int, closed dmRelayClose) (relay string, schedule bool, terminal bool) {
	relay = strings.TrimSpace(closed.relayURL)
	if relay == "" {
		return "", false, true
	}
	if generation[relay] != closed.generation {
		return relay, false, false
	}
	reportedRelay := strings.TrimSpace(closed.reportedRelayURL)
	if reportedRelay == "" {
		reportedRelay = relay
	}
	return relay, b.handleDMRelayClose(reportedRelay, closed.reason, closed.handledAuth), false
}

func (b *DMBus) runHubSubscription(filter nostr.Filter) bool {
	subCtx, cancel := context.WithCancel(b.ctx)
	defer cancel()

	relays := b.currentRelays()
	queueCap := max(len(relays)*2, 8)
	closedCh := make(chan dmRelayClose, queueCap)
	resubscribeCh := make(chan dmRelayRetry, queueCap)
	pending := map[string]int{}
	generation := map[string]int{}

	nextGeneration := func(relay string) int {
		relay = strings.TrimSpace(relay)
		generation[relay]++
		return generation[relay]
	}

	emitRelayClose := func(close dmRelayClose) {
		select {
		case closedCh <- close:
		default:
			go func() {
				select {
				case <-subCtx.Done():
				case closedCh <- close:
				}
			}()
		}
	}

	subscribeRelay := func(relay string, filter nostr.Filter, gen int) bool {
		relayKey := strings.TrimSpace(relay)
		if relayKey == "" {
			return true
		}
		b.receiveHealth.update(subCtx, relayKey, "connecting")
		if _, err := b.hub.Subscribe(subCtx, SubOpts{
			ID:      b.dmSubID(relayKey, gen),
			Filter:  filter,
			Relays:  []string{relayKey},
			OnEvent: b.handleInbound,
			OnHealth: func(_ string, health relaypool.SubscriptionHealth) {
				b.receiveHealth.update(subCtx, relayKey, string(health))
			},
			OnClosed: func(closedRelay *nostr.Relay, reason string, handledAuth bool) {
				reportedRelay := relayKey
				if closedRelay != nil && strings.TrimSpace(closedRelay.URL) != "" {
					reportedRelay = strings.TrimSpace(closedRelay.URL)
				}
				emitRelayClose(dmRelayClose{relayURL: relayKey, reportedRelayURL: reportedRelay, reason: reason, generation: gen, handledAuth: handledAuth})
			},
		}); err != nil {
			if b.health != nil {
				b.health.RecordFailure(relayKey)
			}
			b.receiveHealth.update(subCtx, relayKey, "disconnected")
			b.emitErr(fmt.Errorf("dm subscription start relay=%s: %w", relayKey, err))
			return false
		}
		return true
	}

	scheduleResubscribe := func(relay string, gen int) {
		relay = strings.TrimSpace(relay)
		if relay == "" {
			return
		}
		if pendingGen, ok := pending[relay]; ok && pendingGen >= gen {
			return
		}
		pending[relay] = gen
		go func(relay string, gen int) {
			for {
				if subCtx.Err() != nil {
					return
				}
				if b.health == nil || b.health.Allowed(relay, time.Now()) {
					break
				}
				// Sleep for the exact remaining cooldown instead of polling.
				wait := b.health.NextAllowedIn(relay, time.Now())
				if wait <= 0 {
					break
				}
				select {
				case <-subCtx.Done():
					return
				case <-time.After(wait):
				}
			}
			select {
			case <-subCtx.Done():
			case resubscribeCh <- dmRelayRetry{relayURL: relay, generation: gen}:
			}
		}(relay, gen)
	}

	started := 0
	for _, relay := range relays {
		gen := nextGeneration(relay)
		if subscribeRelay(relay, filter, gen) {
			started++
			continue
		}
		scheduleResubscribe(relay, gen)
	}
	if started == 0 {
		return false
	}

	for {
		select {
		case <-b.ctx.Done():
			for relay, gen := range generation {
				b.hub.Unsubscribe(b.dmSubID(relay, gen))
			}
			return true
		case <-b.rebindCh:
			for relay, gen := range generation {
				b.hub.Unsubscribe(b.dmSubID(relay, gen))
			}
			return true
		case closed := <-closedCh:
			relay, schedule, terminal := b.processDMRelayClose(generation, closed)
			if terminal {
				return false
			}
			if !schedule {
				continue
			}
			b.hub.Unsubscribe(b.dmSubID(relay, closed.generation))
			scheduleResubscribe(relay, closed.generation)
		case retry := <-resubscribeCh:
			relay := strings.TrimSpace(retry.relayURL)
			if relay == "" {
				continue
			}
			if pending[relay] != retry.generation {
				continue
			}
			delete(pending, relay)
			if !containsRelay(b.currentRelays(), relay) {
				continue
			}
			gen := nextGeneration(relay)
			resubscribeFilter := b.dmFilter(b.resubscribeSinceUnix())
			if !subscribeRelay(relay, resubscribeFilter, gen) {
				scheduleResubscribe(relay, gen)
			}
		}
	}
}

func (b *DMBus) emitErr(err error) {
	if b.onError != nil && err != nil {
		b.onError(err)
	}
}

func (b *DMBus) markSeen(id string) bool {
	b.seenMu.Lock()
	defer b.seenMu.Unlock()

	if _, ok := b.seenSet[id]; ok {
		return true
	}

	b.seenSet[id] = struct{}{}
	b.seenList = append(b.seenList, id)
	if len(b.seenList) > b.seenCap {
		victim := b.seenList[0]
		b.seenList = b.seenList[1:]
		delete(b.seenSet, victim)
	}
	return false
}

// NIP04Encrypter is an optional interface for signers that support NIP-04
// AES-CBC encryption (distinct from the NIP-44 Cipher interface on nostr.Keyer).
type NIP04Encrypter interface {
	EncryptNIP04(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error)
}

func publishEncryptedDM(ctx context.Context, pool *relaypool.Pool, ks nostr.Keyer, relays []string, to nostr.PubKey, text string) (string, error) {
	return publishEncryptedDMWithRetry(ctx, pool, ks, ks, relays, to, text, nil)
}

func publishEncryptedDMWithRetry(ctx context.Context, pool *relaypool.Pool, signer nostr.Keyer, crypto nostr.Keyer, relays []string, to nostr.PubKey, text string, health *RelayHealthTracker) (string, error) {
	if pool == nil {
		return "", fmt.Errorf("publish dm: pool is required")
	}
	if signer == nil {
		return "", fmt.Errorf("publish dm: signer is required")
	}
	var err error
	text, err = sanitizeDMText(text)
	if err != nil {
		return "", err
	}
	enc, ok := crypto.(NIP04Encrypter)
	if !ok {
		return "", fmt.Errorf("keyer does not support NIP-04 encryption; use a local key signer")
	}
	ciphertext, err := enc.EncryptNIP04(ctx, text, to)
	if err != nil {
		return "", err
	}

	evt := nostr.Event{
		Kind:      nostr.KindEncryptedDirectMessage,
		CreatedAt: nostr.Now(),
		Tags:      nostr.Tags{{"p", to.Hex()}},
		Content:   ciphertext,
	}
	if err := signer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("sign dm event: %w", err)
	}

	maxAttempts := 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		attemptRelays := relays
		if health != nil {
			attemptRelays = health.Candidates(relays, time.Now())
		}
		// Use explicit timeout per attempt to properly wait for OK responses.
		// The nostr library defaults to 7s if no deadline is set.
		pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
		published := false
		for result := range pool.PublishMany(pubCtx, attemptRelays, evt) {
			if result.Error == nil {
				published = true
				if health != nil {
					health.RecordSuccess(result.RelayURL)
				}
				continue
			}
			if health != nil {
				health.RecordFailure(result.RelayURL)
			}
			lastErr = fmt.Errorf("relay %s: %w", result.RelayURL, result.Error)
		}
		pubCancel()
		if published {
			return evt.ID.Hex(), nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if attempt < maxAttempts-1 {
			backoff := time.Duration(150*(1<<attempt)) * time.Millisecond
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no relay accepted publish")
	}
	return "", lastErr
}

func decryptNIP04(sk nostr.SecretKey, sender nostr.PubKey, content string) (string, error) {
	shared, err := nip04.ComputeSharedSecret(sender, [32]byte(sk))
	if err != nil {
		return "", fmt.Errorf("compute shared secret: %w", err)
	}
	plaintext, err := decryptNIP04WithSharedSecret(shared, content)
	if err != nil {
		return "", err
	}
	return plaintext, nil
}

func decryptNIP04WithSharedSecret(shared []byte, content string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(content), "?iv=", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", fmt.Errorf("invalid ciphertext format")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("decode ciphertext: %w", err)
	}
	iv, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("decode iv: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return "", fmt.Errorf("invalid iv length: %d", len(iv))
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return "", fmt.Errorf("invalid ciphertext length")
	}
	block, err := aes.NewCipher(shared)
	if err != nil {
		return "", fmt.Errorf("create cipher: %w", err)
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plaintext, ciphertext)
	plaintext, err = pkcs7Unpad(plaintext, aes.BlockSize)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(plaintext) {
		return "", ErrInvalidPlaintext
	}
	return string(plaintext), nil
}

func pkcs7Unpad(plaintext []byte, blockSize int) ([]byte, error) {
	if len(plaintext) == 0 || len(plaintext)%blockSize != 0 {
		return nil, ErrInvalidPadding
	}
	padding := int(plaintext[len(plaintext)-1])
	if padding == 0 || padding > blockSize || padding > len(plaintext) {
		return nil, ErrInvalidPadding
	}
	for _, b := range plaintext[len(plaintext)-padding:] {
		if int(b) != padding {
			return nil, ErrInvalidPadding
		}
	}
	return plaintext[:len(plaintext)-padding], nil
}

func encryptNIP04(sk nostr.SecretKey, recipient nostr.PubKey, plaintext string) (string, error) {
	shared, err := nip04.ComputeSharedSecret(recipient, [32]byte(sk))
	if err != nil {
		return "", fmt.Errorf("compute shared secret: %w", err)
	}
	ciphertext, err := nip04.Encrypt(plaintext, shared)
	if err != nil {
		return "", err
	}
	return ciphertext, nil
}

func (b *DMBus) currentRelays() []string {
	b.relaysMu.RLock()
	defer b.relaysMu.RUnlock()
	out := make([]string, len(b.relays))
	copy(out, b.relays)
	return out
}

// Deprecated: NIP-04 code should use validateNIP04OutboundDMText from dm_text.go.
// This function is kept temporarily for any internal DMBus paths that haven't
// been migrated yet, but new code should not call it.
func sanitizeDMText(text string) (string, error) {
	return validateNIP04OutboundDMText(text)
}

// chunkNIP04DMText splits NIP-04 DM text into chunks that fit within the
// NIP-04 size limit (maxNIP04OutboundPlaintextRunes). It tries to break at
// paragraph boundaries (double newline), then sentence endings, then word
// boundaries, falling back to hard rune splits.
//
// Use this ONLY for NIP-04 messages. Do NOT use for NIP-17.
func chunkNIP04DMText(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runeCount := utf8.RuneCountInString(text)
	if runeCount <= maxDMPlaintextRunes {
		return []string{text}
	}

	var chunks []string
	remaining := text

	for len(remaining) > 0 {
		remaining = strings.TrimSpace(remaining)
		if remaining == "" {
			break
		}
		runeCount := utf8.RuneCountInString(remaining)
		if runeCount <= maxDMPlaintextRunes {
			chunks = append(chunks, remaining)
			break
		}

		// Find a good break point within the limit
		breakAt := findDMChunkBreak(remaining, maxDMPlaintextRunes)
		chunk := strings.TrimSpace(remaining[:breakAt])
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
		remaining = remaining[breakAt:]
	}

	return chunks
}

// findDMChunkBreak finds the best byte offset to split text, preferring
// paragraph > sentence > word > hard rune boundaries.
func findDMChunkBreak(text string, maxRunes int) int {
	// Convert rune limit to approximate byte position
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return len(text)
	}
	maxBytes := len(string(runes[:maxRunes]))

	// Try paragraph break (double newline)
	if idx := strings.LastIndex(text[:maxBytes], "\n\n"); idx > maxBytes/2 {
		return idx + 2
	}

	// Try sentence break (. ! ? followed by space or newline)
	for i := maxBytes - 1; i > maxBytes/2; i-- {
		if i >= len(text) {
			continue
		}
		if (text[i] == '.' || text[i] == '!' || text[i] == '?') && i+1 < len(text) {
			next := text[i+1]
			if next == ' ' || next == '\n' || next == '\t' {
				return i + 1
			}
		}
	}

	// Try word break (space or newline)
	if idx := strings.LastIndexAny(text[:maxBytes], " \t\n"); idx > maxBytes/2 {
		return idx + 1
	}

	// Hard break at rune boundary
	return maxBytes
}
