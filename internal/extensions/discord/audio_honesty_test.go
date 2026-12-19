package discord

import (
	"context"
	"strings"
	"testing"

	"metiq/internal/plugins/sdk"
)

func TestDiscordSendAudioReturnsExplicitError(t *testing.T) {
	b := &discordBot{channelID: "discord-main", discordChannelID: "ch-123"}
	err := b.SendAudio(context.Background(), []byte("audio-bytes"), "mp3")
	if err == nil {
		t.Fatal("expected explicit format error from SendAudio, got nil")
	}
	if !strings.Contains(err.Error(), "mismatched audio format") {
		t.Fatalf("expected format error, got: %v", err)
	}
	var _ sdk.AudioHandle = b
}
