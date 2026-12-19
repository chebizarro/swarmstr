package context

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCompactionPreservesOpenToolExchange(t *testing.T) {
	messages := []Message{
		{Role: "user", Content: "old"},
		{Role: "assistant", ToolCalls: []ToolCallRef{{ID: "pending", Name: "search"}}},
		{Role: "user", Content: "recent"},
	}
	if got := adjustIndexToPreserveToolPairs(messages, 2); got != 1 {
		t.Fatalf("cut %d drops an open call", got)
	}
}

func TestCompactionRevisionConflictKeepsHistory(t *testing.T) {
	ctx := context.Background()
	engine := NewWindowedEngine(50)
	messages := make([]Message, 10)
	for i := range messages {
		messages[i] = Message{Role: "user", Content: strings.Repeat("earlier ", 10)}
	}
	if _, err := engine.Bootstrap(ctx, "s", messages); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	config := DefaultSessionMemoryCompactConfig
	config.MinTokens, config.MaxTokens, config.MinTextBlockMessages = 1, 30, 1
	config.SummaryGenerator = SummaryGeneratorFunc(func(context.Context, []Message, string) (string, error) {
		close(entered)
		<-release
		return "summary", nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := engine.CompactWithSessionMemory(ctx, "s", "", config)
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("compaction ended before summarization: %v", err)
	}
	_, ingestErr := engine.Ingest(ctx, "s", Message{Role: "assistant", Content: "new tail"})
	close(release)
	if err := <-done; !errors.Is(err, ErrCompactionConflict) || ingestErr != nil {
		t.Fatalf("compact=%v ingest=%v", err, ingestErr)
	}
	assembled, err := engine.Assemble(ctx, "s", 0)
	if err != nil || len(assembled.Messages) != len(messages)+1 || assembled.Messages[len(messages)].Content != "new tail" || assembled.SystemPromptAddition != "" {
		t.Fatalf("history changed: %+v (%v)", assembled, err)
	}
}
