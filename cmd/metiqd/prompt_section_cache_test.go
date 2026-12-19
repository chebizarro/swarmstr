package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/store/state"
)

func TestPromptSectionCacheKey_IncludesThinkingLevel(t *testing.T) {
	if got := promptSectionCacheKey("main", ""); got != "main" {
		t.Errorf("empty thinking level should yield bare agent key, got %q", got)
	}
	if promptSectionCacheKey("main", "high") == promptSectionCacheKey("main", "low") {
		t.Error("different thinking levels must produce different cache keys")
	}
	if promptSectionCacheKey("main", "high") == promptSectionCacheKey("main", "") {
		t.Error("a set thinking level must differ from the unset key")
	}
	if promptSectionCacheKey("main", " high ") != promptSectionCacheKey("main", "high") {
		t.Error("thinking level should be trimmed before keying")
	}
}

// TestBuildTurnPromptEnvelope_SessionThinkingLevelAppliesAfterCacheWarm asserts
// that changing a session's thinking level takes effect on the next turn even
// after the prompt-section cache is warm (swarmstr-2yhb). Previously the cache
// was keyed by agent/config generation only, so the first-seen thinking level
// stuck for the life of the cache entry.
func TestBuildTurnPromptEnvelope_SessionThinkingLevelAppliesAfterCacheWarm(t *testing.T) {
	clearPromptSectionCache()

	base := turnPromptBuilderParams{
		Config:    state.ConfigDoc{},
		SessionID: "sess-think",
		AgentID:   "main",
		Channel:   "nostr",
	}

	off := base
	off.SessionThinkingLevel = "off"
	first := buildTurnPromptEnvelope(off)
	if !strings.Contains(first.StaticSystemPrompt, "thinking=off") {
		t.Fatalf("expected first (cache-filling) prompt to reflect thinking=off, got: %q", first.StaticSystemPrompt)
	}

	// Cache is now warm for agent "main"; change the session thinking level.
	high := base
	high.SessionThinkingLevel = "high"
	second := buildTurnPromptEnvelope(high)
	if !strings.Contains(second.StaticSystemPrompt, "thinking=high") {
		t.Fatalf("expected changed session thinking level to apply on a warm cache, got: %q", second.StaticSystemPrompt)
	}
	if strings.Contains(second.StaticSystemPrompt, "thinking=off") {
		t.Fatalf("stale thinking=off leaked after level change: %q", second.StaticSystemPrompt)
	}
}

func TestBootstrapWarmCacheRevalidatesWorkingDirectory(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	nested := filepath.Join(root, "inside")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "CLAUDE.md"), []byte("only the inside project guidance"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "work")
	if err := os.Symlink(nested, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	params := turnPromptBuilderParams{Config: state.ConfigDoc{Agents: []state.AgentConfig{{ID: "bootstrap-cache-test", WorkspaceDir: root}}}, AgentID: "bootstrap-cache-test", WorkingDir: link}
	if got := buildTurnPromptEnvelope(params); !strings.Contains(got.StaticSystemPrompt, "only the inside project guidance") {
		t.Fatal("nested project guidance missing")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got := buildTurnPromptEnvelope(params); strings.Contains(got.StaticSystemPrompt, "only the inside project guidance") {
		t.Fatal("cache injected guidance for a no-longer-contained directory")
	}
}

func TestPromptSectionCache_GetMissOnEmpty(t *testing.T) {
	cache := &promptSectionCache{
		entries: make(map[string]promptSectionCacheEntry),
	}
	_, ok := cache.get("agent1", 0)
	if ok {
		t.Error("expected cache miss on empty cache")
	}
}

func TestPromptSectionCache_SetAndGet(t *testing.T) {
	cache := &promptSectionCache{
		entries: make(map[string]promptSectionCacheEntry),
	}
	entry := promptSectionCacheEntry{
		staticSystemPrompt:  "You are a helpful assistant.",
		contextWindowTokens: 200000,
		configGeneration:    1,
	}
	cache.set("agent1", entry)

	got, ok := cache.get("agent1", 1)
	if !ok {
		t.Fatal("expected cache hit")
	}
	if got.staticSystemPrompt != entry.staticSystemPrompt {
		t.Errorf("got %q, want %q", got.staticSystemPrompt, entry.staticSystemPrompt)
	}
	if got.contextWindowTokens != entry.contextWindowTokens {
		t.Errorf("got %d, want %d", got.contextWindowTokens, entry.contextWindowTokens)
	}
}

func TestPromptSectionCache_StaleOnGenerationMismatch(t *testing.T) {
	cache := &promptSectionCache{
		entries: make(map[string]promptSectionCacheEntry),
	}
	cache.set("agent1", promptSectionCacheEntry{
		staticSystemPrompt:  "old prompt",
		contextWindowTokens: 100000,
		configGeneration:    1,
	})

	// Different generation → cache miss.
	_, ok := cache.get("agent1", 2)
	if ok {
		t.Error("expected cache miss when generation doesn't match")
	}
}

func TestPromptSectionCache_Clear(t *testing.T) {
	cache := &promptSectionCache{
		entries: make(map[string]promptSectionCacheEntry),
	}
	cache.set("agent1", promptSectionCacheEntry{
		staticSystemPrompt: "prompt1",
		configGeneration:   1,
	})
	cache.set("agent2", promptSectionCacheEntry{
		staticSystemPrompt: "prompt2",
		configGeneration:   1,
	})

	cache.clear()

	if _, ok := cache.get("agent1", 1); ok {
		t.Error("expected miss after clear")
	}
	if _, ok := cache.get("agent2", 1); ok {
		t.Error("expected miss after clear")
	}
}

func TestPromptSectionCache_MultipleAgents(t *testing.T) {
	cache := &promptSectionCache{
		entries: make(map[string]promptSectionCacheEntry),
	}
	cache.set("main", promptSectionCacheEntry{
		staticSystemPrompt: "main prompt",
		configGeneration:   5,
	})
	cache.set("worker", promptSectionCacheEntry{
		staticSystemPrompt: "worker prompt",
		configGeneration:   5,
	})

	got1, ok1 := cache.get("main", 5)
	got2, ok2 := cache.get("worker", 5)
	if !ok1 || !ok2 {
		t.Fatal("expected both agents to hit cache")
	}
	if got1.staticSystemPrompt != "main prompt" {
		t.Errorf("main got %q", got1.staticSystemPrompt)
	}
	if got2.staticSystemPrompt != "worker prompt" {
		t.Errorf("worker got %q", got2.staticSystemPrompt)
	}
}

func TestClearPromptSectionCache_BumpsGeneration(t *testing.T) {
	// Use the global cache for this test.
	prevGen := promptConfigGeneration.Load()

	globalPromptSectionCache.set("test-agent", promptSectionCacheEntry{
		staticSystemPrompt: "cached",
		configGeneration:   prevGen,
	})

	// Verify hit before clear.
	if _, ok := globalPromptSectionCache.get("test-agent", prevGen); !ok {
		t.Fatal("expected hit before clear")
	}

	clearPromptSectionCache()

	newGen := promptConfigGeneration.Load()
	if newGen <= prevGen {
		t.Errorf("expected generation to increase: %d → %d", prevGen, newGen)
	}

	// Old generation → miss.
	if _, ok := globalPromptSectionCache.get("test-agent", prevGen); ok {
		t.Error("expected miss after clear (old generation)")
	}
	// New generation → also miss (cache was cleared).
	if _, ok := globalPromptSectionCache.get("test-agent", newGen); ok {
		t.Error("expected miss after clear (new generation)")
	}
}

func TestBumpPromptConfigGeneration_InvalidatesWithoutClearing(t *testing.T) {
	gen := promptConfigGeneration.Load()

	globalPromptSectionCache.set("bump-test", promptSectionCacheEntry{
		staticSystemPrompt: "cached",
		configGeneration:   gen,
	})

	bumpPromptConfigGeneration()
	newGen := promptConfigGeneration.Load()

	// Entry still exists in the map...
	globalPromptSectionCache.mu.RLock()
	_, exists := globalPromptSectionCache.entries["bump-test"]
	globalPromptSectionCache.mu.RUnlock()
	if !exists {
		t.Error("expected entry to still exist in map after bump")
	}

	// ...but get() returns miss because generation changed.
	if _, ok := globalPromptSectionCache.get("bump-test", newGen); ok {
		t.Error("expected miss after generation bump (entry has old gen)")
	}

	// Clean up.
	globalPromptSectionCache.clear()
}
