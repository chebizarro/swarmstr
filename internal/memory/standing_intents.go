package memory

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	maxIntentsPerScope = 32
	maxIntentFires     = 3
	maxIntentAge       = 90 * 24 * time.Hour
)

// IntentScope is derived by the caller from authenticated transport identity;
// content, model output and caller-supplied sender labels are not authority.
type IntentScope struct {
	Agent, Conversation, Sender string
}

func (s IntentScope) valid() bool { return s.Agent != "" && s.Conversation != "" && s.Sender != "" }

type StandingIntent struct {
	ID              string      `json:"id"`
	Scope           IntentScope `json:"scope"`
	Trigger         string      `json:"trigger"`
	Reminder        string      `json:"reminder"`
	State           string      `json:"state"`
	ExpiresAt       time.Time   `json:"expiresAt"`
	LastFiredAt     time.Time   `json:"lastFiredAt,omitempty"`
	CooldownSeconds int64       `json:"cooldownSeconds"`
	MaxFires        int         `json:"maxFires"`
	FireCount       int         `json:"fireCount"`
	TurnIDs         []string    `json:"claimedTurns,omitempty"`
}

func ArmStandingIntent(store Store, scope IntentScope, id, trigger, reminder string, now time.Time, expiry, cooldown time.Duration, maxFires int) (StandingIntent, error) {
	i := lifecycleIndex(store)
	if i == nil {
		return StandingIntent{}, errors.New("standing intents unavailable")
	}
	trigger, reminder = strings.TrimSpace(trigger), strings.TrimSpace(reminder)
	terms := intentTerms(trigger)
	if !scope.valid() || id == "" || len(id) > 256 || len(trigger) > 256 || len(terms) == 0 || reminder == "" || len(reminder) > 350 {
		return StandingIntent{}, errors.New("invalid standing intent")
	}
	if expiry == 0 {
		expiry = maxIntentAge
	}
	if cooldown == 0 {
		cooldown = 24 * time.Hour
	}
	if maxFires == 0 {
		maxFires = maxIntentFires
	}
	if expiry < time.Second || expiry > maxIntentAge || cooldown < time.Second || cooldown > maxIntentAge || maxFires < 1 || maxFires > 100 {
		return StandingIntent{}, errors.New("invalid standing intent limits")
	}
	intent := StandingIntent{ID: id, Scope: scope, Trigger: trigger, Reminder: reminder, State: "armed", ExpiresAt: now.Add(expiry), CooldownSeconds: int64(cooldown / time.Second), MaxFires: maxFires}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.blockedLocked(scope.Conversation, "") {
		return StandingIntent{}, ErrSessionForgotten
	}
	key := intentKey(scope, id)
	if previous, exists := i.lifecycle.Intents[key]; exists {
		if previous.Trigger != trigger || previous.Reminder != reminder || previous.CooldownSeconds != intent.CooldownSeconds || previous.MaxFires != intent.MaxFires {
			return StandingIntent{}, errors.New("standing intent ID already used")
		}
		return previous, nil
	}
	active := 0
	for _, old := range i.lifecycle.Intents {
		if old.Scope == scope && old.State == "armed" && now.Before(old.ExpiresAt) {
			active++
		}
	}
	if active >= maxIntentsPerScope {
		return StandingIntent{}, errors.New("standing intent capacity reached")
	}
	if i.lifecycle.Intents == nil {
		i.lifecycle.Intents = map[string]StandingIntent{}
	}
	i.lifecycle.Intents[key] = intent
	if err := i.saveLifecycleLocked(); err != nil {
		delete(i.lifecycle.Intents, key)
		return StandingIntent{}, err
	}
	return intent, nil
}

func CancelStandingIntent(store Store, scope IntentScope, id string) (StandingIntent, error) {
	i := lifecycleIndex(store)
	if i == nil || !scope.valid() {
		return StandingIntent{}, errors.New("standing intents unavailable")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	key := intentKey(scope, id)
	old, ok := i.lifecycle.Intents[key]
	if !ok {
		return StandingIntent{}, errors.New("standing intent not found")
	}
	if old.State != "armed" {
		return old, nil
	}
	next := old
	next.State = "cancelled"
	i.lifecycle.Intents[key] = next
	if err := i.saveLifecycleLocked(); err != nil {
		i.lifecycle.Intents[key] = old
		return StandingIntent{}, err
	}
	return next, nil
}

// ClaimStandingIntents atomically commits cooldown, count and turn deduplication
// before returning reminders. A crash after commit may lose delivery but
// cannot fire the same claim twice. This never executes a tool/action.
func ClaimStandingIntents(store Store, scope IntentScope, turnID, prompt string, now time.Time) ([]string, error) {
	i := lifecycleIndex(store)
	if i == nil || !scope.valid() || turnID == "" || len(turnID) > 256 {
		return nil, nil
	}
	prompt = normalizeIntentText(prompt)
	tokens := map[string]bool{}
	for _, term := range intentTerms(prompt) {
		tokens[term] = true
	}
	if len(tokens) == 0 {
		return nil, nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.blockedLocked(scope.Conversation, "") {
		return nil, nil
	}
	var keys []string
	for k, intent := range i.lifecycle.Intents {
		if intent.Scope == scope && slices.Contains(intent.TurnIDs, turnID) {
			return nil, nil
		}
		if intent.Scope == scope && intent.State == "armed" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var reminders []string
	backup := maps.Clone(i.lifecycle.Intents)
	changed := false
	for _, key := range keys {
		intent := i.lifecycle.Intents[key]
		if !now.Before(intent.ExpiresAt) {
			intent.State = "expired"
			i.lifecycle.Intents[key] = intent
			changed = true
			continue
		}
		if len(reminders) >= 3 || slices.Contains(intent.TurnIDs, turnID) || (!intent.LastFiredAt.IsZero() && now.Before(intent.LastFiredAt.Add(time.Duration(intent.CooldownSeconds)*time.Second))) {
			continue
		}
		matches := true
		for _, word := range intentTerms(intent.Trigger) {
			if !tokens[word] && !(strings.ContainsFunc(word, unspacedIntentRune) && strings.Contains(prompt, word)) {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		intent.FireCount++
		intent.LastFiredAt = now
		intent.TurnIDs = append(slices.Clone(intent.TurnIDs), turnID)
		if intent.FireCount >= intent.MaxFires {
			intent.State = "done"
		}
		i.lifecycle.Intents[key] = intent
		reminders = append(reminders, intent.Reminder)
		changed = true
	}
	if changed {
		if err := i.saveLifecycleLocked(); err != nil {
			i.lifecycle.Intents = backup
			return nil, err
		}
	}
	return reminders, nil
}

func normalizeIntentText(text string) string { return norm.NFC.String(strings.ToLower(text)) }

func intentTerms(text string) []string {
	return strings.FieldsFunc(normalizeIntentText(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_' && r != '-' })
}

func unspacedIntentRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func intentKey(s IntentScope, id string) string {
	return fmt.Sprintf("%q/%q/%q/%s", s.Agent, s.Conversation, s.Sender, id)
}
