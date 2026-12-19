package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"time"

	"metiq/internal/plugins/sdk"
)

var commandName = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

func (b *telegramBot) loadUsername(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+b.token+"/getMe", nil)
	if err != nil {
		return
	}
	resp, err := b.client(15 * time.Second).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var result struct {
		OK     bool
		Result struct{ Username string }
	}
	if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result) == nil && result.OK {
		b.botUsername = result.Result.Username
	}
}

func (b *telegramBot) startCommandSync(ctx context.Context) {
	registry := sdk.ChannelCommandRegistry(ctx)
	if registry == nil {
		return
	}
	ctx, b.stopCommands = context.WithCancel(ctx)
	b.commandsDone = make(chan struct{})
	changes, unsubscribe := registry.WatchCommands()
	go func() {
		defer close(b.commandsDone)
		defer unsubscribe()
		for {
			if ctx.Err() != nil {
				return
			}
			if err := b.publishCommands(ctx, registry.Registered()); err != nil && ctx.Err() == nil {
				// Transport errors may contain the bot token in the request URL.
				log.Printf("telegram: command publication failed channel=%s", b.channelID)
			}
			select {
			case <-ctx.Done():
				return
			case <-changes:
			}
		}
	}()
}

func (b *telegramBot) publishCommands(ctx context.Context, names []string) error {
	commands := make([]map[string]string, 0, min(len(names), 100))
	for _, name := range names {
		if commandName.MatchString(name) {
			commands = append(commands, map[string]string{"command": name, "description": "Run /" + name})
			if len(commands) == 100 {
				break
			}
		}
	}
	payload, err := json.Marshal(map[string]any{"commands": commands})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://api.telegram.org/bot%s/setMyCommands", b.token), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return telegramDo(req, b.client(15*time.Second), "setMyCommands")
}
