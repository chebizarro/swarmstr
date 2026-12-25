// Package discord implements a Discord Bot channel extension for metiq.
//
// Registration: import _ "metiq/internal/extensions/discord" in the daemon
// main.go to include this plugin in the binary.
//
// Config schema (under nostr_channels.<name>.config):
//
//	{
//	  "bot_token":  "Bot <token>",      // required: Discord bot token (include "Bot " prefix)
//	  "channel_id": "1234567890",       // required: Discord channel ID to listen/send on
//	  "guild_id":        "1234567890",   // optional: enables guild directory methods
//	  "application_id": "1234567890",    // optional: enables slash command registration
//	  "slash_command":  "metiq"          // optional: slash command name
//	}
//
// To add a Discord channel to your metiq config:
//
//	"nostr_channels": {
//	  "discord-main": {
//	    "kind": "discord",
//	    "config": {
//	      "bot_token":  "Bot YOUR_TOKEN",
//	      "channel_id": "YOUR_CHANNEL_ID"
//	    }
//	  }
//	}
//
// The extension uses Discord's REST API for outbound messages and the Discord
// Gateway WebSocket for inbound real-time events.
package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"metiq/internal/extensions/channelmedia"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func init() {
	sdk.RegisterChannelConstructor("discord", func() sdk.ChannelPlugin { return &DiscordPlugin{} })
}

// DiscordPlugin is the factory for Discord Bot channel instances.
type DiscordPlugin struct {
	mediaFetch mediaFetcher
	gatewayURL string
	httpClient *http.Client
}

func (d *DiscordPlugin) ID() string   { return "discord" }
func (d *DiscordPlugin) Type() string { return "Discord Bot" }

func (d *DiscordPlugin) ConfigSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"bot_token": map[string]any{
				"type":        "string",
				"description": "Discord bot token. Include the 'Bot ' prefix: 'Bot ABC...'",
			},
			"channel_id": map[string]any{
				"type":        "string",
				"description": "Discord channel ID to listen on and send messages to.",
			},
			"guild_id": map[string]any{
				"type":        "string",
				"description": "Optional Discord guild ID used by directory and thread-list gateway methods.",
			},
			"application_id": map[string]any{
				"type":        "string",
				"description": "Optional Discord application ID used to register slash commands.",
			},
			"slash_command": map[string]any{
				"type":        "string",
				"description": "Optional slash command name to register. Defaults to 'metiq'.",
			},
		},
		"required": []string{"bot_token", "channel_id"},
	}
}

// Capabilities declares the features supported by the Discord Bot channel.
func (d *DiscordPlugin) Capabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		Typing:          true,
		Audio:           true,
		Reactions:       true,
		Threads:         true,
		Edit:            true,
		MultiAccount:    true,
		Media:           true,
		DirectTextMedia: true,
	}
}

func (d *DiscordPlugin) GatewayMethods() []sdk.GatewayMethod {
	return channels.AccountScopedGatewayMethods(d.ID(), []sdk.GatewayMethod{
		{
			Method:      "discord.send",
			Description: "Send a message to a Discord channel",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				token, _ := params["bot_token"].(string)
				channelID, _ := params["channel_id"].(string)
				text, _ := params["text"].(string)
				if token == "" || channelID == "" || text == "" {
					return nil, fmt.Errorf("discord.send: bot_token, channel_id, and text are required")
				}
				msgID, err := sendDiscordPayload(ctx, token, channelID, map[string]any{"content": text})
				if err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "message_id": msgID}, nil
			},
		},
		{
			Method:      "discord.send_media",
			Description: "Send a Discord message with an attached media URL embed",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				return discordSendRich(ctx, params, "discord.send_media", func(text string, params map[string]any) (map[string]any, error) {
					mediaURL, _ := params["media_url"].(string)
					if mediaURL == "" {
						return nil, fmt.Errorf("discord.send_media: media_url is required")
					}
					payload := map[string]any{"content": text, "embeds": []map[string]any{{"url": mediaURL, "image": map[string]any{"url": mediaURL}}}}
					return payload, nil
				})
			},
		},
		{
			Method:      "discord.send_poll",
			Description: "Send a Discord poll message",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				return discordSendRich(ctx, params, "discord.send_poll", func(text string, params map[string]any) (map[string]any, error) {
					question, _ := params["question"].(string)
					answers, ok := params["answers"].([]any)
					if question == "" || !ok || len(answers) == 0 {
						return nil, fmt.Errorf("discord.send_poll: question and answers are required")
					}
					pollAnswers := make([]map[string]any, 0, len(answers))
					for _, answer := range answers {
						label, _ := answer.(string)
						if strings.TrimSpace(label) != "" {
							pollAnswers = append(pollAnswers, map[string]any{"poll_media": map[string]any{"text": label}})
						}
					}
					return map[string]any{"content": text, "poll": map[string]any{"question": map[string]any{"text": question}, "answers": pollAnswers, "duration": 24, "allow_multiselect": false}}, nil
				})
			},
		},
		{
			Method:      "discord.send_components",
			Description: "Send a Discord message with components",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				return discordSendRich(ctx, params, "discord.send_components", func(text string, params map[string]any) (map[string]any, error) {
					components, ok := params["components"].([]any)
					if !ok || len(components) == 0 {
						return nil, fmt.Errorf("discord.send_components: components are required")
					}
					return map[string]any{"content": text, "components": components}, nil
				})
			},
		},
		discordRESTMethod("discord.guild", "Fetch a Discord guild", http.MethodGet, func(params map[string]any) (string, map[string]any, error) {
			guildID, _ := params["guild_id"].(string)
			if guildID == "" {
				return "", nil, fmt.Errorf("discord.guild: guild_id is required")
			}
			return fmt.Sprintf("%s/guilds/%s", discordAPIBase, guildID), nil, nil
		}),
		discordRESTMethod("discord.list_guilds", "List guilds visible to the Discord bot", http.MethodGet, func(params map[string]any) (string, map[string]any, error) {
			return discordAPIBase + "/users/@me/guilds", nil, nil
		}),
		discordRESTMethod("discord.list_channels", "List Discord guild channels", http.MethodGet, discordGuildChannelsRoute("discord.list_channels")),
		discordRESTMethod("discord.directory", "List Discord guild channels", http.MethodGet, discordGuildChannelsRoute("discord.directory")),
		discordRESTMethod("discord.create_channel", "Create a Discord guild channel", http.MethodPost, func(params map[string]any) (string, map[string]any, error) {
			guildID, _ := params["guild_id"].(string)
			name, _ := params["name"].(string)
			if guildID == "" || strings.TrimSpace(name) == "" {
				return "", nil, fmt.Errorf("discord.create_channel: guild_id and name are required")
			}
			payload := map[string]any{"name": name}
			if typ, ok := params["type"].(float64); ok {
				payload["type"] = int(typ)
			} else if typ, ok := params["type"].(int); ok {
				payload["type"] = typ
			}
			if parentID, _ := params["parent_id"].(string); parentID != "" {
				payload["parent_id"] = parentID
			}
			if topic, _ := params["topic"].(string); topic != "" {
				payload["topic"] = topic
			}
			return fmt.Sprintf("%s/guilds/%s/channels", discordAPIBase, guildID), payload, nil
		}),
		discordRESTMethod("discord.update_channel", "Update a Discord channel/category", http.MethodPatch, discordChannelPayloadRoute("discord.update_channel")),
		discordRESTMethod("discord.delete_channel", "Delete a Discord channel/category", http.MethodDelete, func(params map[string]any) (string, map[string]any, error) {
			channelID, _ := params["channel_id"].(string)
			if channelID == "" {
				return "", nil, fmt.Errorf("discord.delete_channel: channel_id is required")
			}
			return fmt.Sprintf("%s/channels/%s", discordAPIBase, channelID), nil, nil
		}),
		discordRESTMethod("discord.create_thread", "Create a Discord thread from a message or channel", http.MethodPost, discordCreateThreadRoute),
		discordRESTMethod("discord.list_threads", "List active Discord threads for a guild", http.MethodGet, func(params map[string]any) (string, map[string]any, error) {
			guildID, _ := params["guild_id"].(string)
			if guildID == "" {
				return "", nil, fmt.Errorf("discord.list_threads: guild_id is required")
			}
			return fmt.Sprintf("%s/guilds/%s/threads/active", discordAPIBase, guildID), nil, nil
		}),
		discordArchivedThreadsMethod(),
		discordRESTMethod("discord.rename_thread", "Rename a Discord thread", http.MethodPatch, discordRenameThreadRoute),
		discordReopenThreadMethod(),
		discordRESTMethod("discord.pin_message", "Pin a Discord message", http.MethodPut, discordMessagePinRoute("discord.pin_message")),
		discordRESTMethod("discord.unpin_message", "Unpin a Discord message", http.MethodDelete, discordMessagePinRoute("discord.unpin_message")),
		discordRESTMethod("discord.list_pins", "List pinned Discord messages", http.MethodGet, func(params map[string]any) (string, map[string]any, error) {
			channelID, _ := params["channel_id"].(string)
			if channelID == "" {
				return "", nil, fmt.Errorf("discord.list_pins: channel_id is required")
			}
			return fmt.Sprintf("%s/channels/%s/pins", discordAPIBase, channelID), nil, nil
		}),
		discordRESTMethod("discord.fetch_message", "Fetch a Discord message", http.MethodGet, discordMessageRoute("discord.fetch_message")),
		discordRESTMethod("discord.fetch_reactions", "Fetch users for one reaction on a Discord message", http.MethodGet, discordReactionUsersRoute("discord.fetch_reactions")),
		discordRESTMethod("discord.add_reaction", "Add a Discord reaction", http.MethodPut, discordOwnReactionRoute("discord.add_reaction")),
		discordRESTMethod("discord.remove_reaction", "Remove the bot's Discord reaction", http.MethodDelete, discordOwnReactionRoute("discord.remove_reaction")),
		discordListReactionsMethod(),
		discordClearOwnReactionsMethod(),
	})
}

func (d *DiscordPlugin) Connect(
	ctx context.Context,
	channelID string,
	cfg map[string]any,
	onMessage func(sdk.InboundChannelMessage),
) (sdk.ChannelHandle, error) {
	token, _ := cfg["bot_token"].(string)
	discordChannelID, _ := cfg["channel_id"].(string)
	guildID, _ := cfg["guild_id"].(string)
	applicationID, _ := cfg["application_id"].(string)
	commandName, _ := cfg["slash_command"].(string)
	if strings.TrimSpace(commandName) == "" {
		commandName = "metiq"
	}

	if token == "" {
		return nil, fmt.Errorf("discord channel %q: config.bot_token is required", channelID)
	}
	if discordChannelID == "" {
		return nil, fmt.Errorf("discord channel %q: config.channel_id is required", channelID)
	}

	bot := &discordBot{
		channelID:        channelID,
		token:            token,
		discordChannelID: discordChannelID,
		guildID:          guildID,
		applicationID:    strings.TrimSpace(applicationID),
		slashCommand:     strings.TrimSpace(commandName),
		onMessage:        onMessage,
		done:             make(chan struct{}),
		gatewayURL:       d.gatewayURL,
		httpClient:       d.httpClient, mediaFetch: d.mediaFetch, seen: channels.NewSeenCache(), stopped: make(chan struct{}),
		restScheduler: channels.NewRESTScheduler(5, 5),
	}

	if bot.applicationID != "" {
		if err := bot.registerApplicationCommands(ctx); err != nil {
			log.Printf("discord: slash command registration failed channel=%s: %v", channelID, err)
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	bot.cancel = cancel
	go func() { defer close(bot.stopped); bot.runGateway(runCtx) }()
	log.Printf("discord: gateway started for channel %s (discord_channel=%s)", channelID, discordChannelID)
	return bot, nil
}

// ─── Bot implementation ───────────────────────────────────────────────────────

const (
	discordAPIBase    = "https://discord.com/api/v10"
	discordGatewayURL = "wss://gateway.discord.gg/?v=10&encoding=json"
)

var defaultDiscordRESTScheduler = channels.NewRESTScheduler(5, 5)

type discordBot struct {
	mediaFetch        mediaFetcher
	seen              *channels.SeenCache
	closeOnce         sync.Once
	cancel            context.CancelFunc
	stopped           chan struct{}
	mu                sync.Mutex
	channelID         string
	token             string
	discordChannelID  string
	guildID           string
	applicationID     string
	slashCommand      string
	onMessage         func(sdk.InboundChannelMessage)
	done              chan struct{}
	httpClient        *http.Client
	gatewayURL        string
	channelMetaLoaded bool
	isThreadChannel   bool
	restScheduler     *channels.RESTScheduler
}

func (b *discordBot) ID() string { return b.channelID }

func (b *discordBot) client(timeout time.Duration) *http.Client {
	if b.httpClient != nil {
		return b.httpClient
	}
	return &http.Client{Timeout: timeout}
}

func isDiscordThreadType(kind int) bool {
	switch kind {
	case 10, 11, 12:
		return true
	default:
		return false
	}
}

func (b *discordBot) ensureChannelMetadata(ctx context.Context) {
	b.mu.Lock()
	if b.channelMetaLoaded {
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()

	apiURL := fmt.Sprintf("%s/channels/%s", discordAPIBase, b.discordChannelID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", b.token)

	resp, err := discordDo(ctx, b.client(10*time.Second), b.restScheduler, req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}

	var channel struct {
		Type int `json:"type"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&channel); err != nil {
		return
	}

	b.mu.Lock()
	b.channelMetaLoaded = true
	b.isThreadChannel = isDiscordThreadType(channel.Type)
	b.mu.Unlock()
}

func (b *discordBot) Send(ctx context.Context, text string) error {
	_, err := b.SendWithReceipt(ctx, text)
	return err
}

func (b *discordBot) SendWithReceipt(ctx context.Context, text string) (channels.DeliveryReceipt, error) {
	msgID, err := sendDiscordPayloadWithClient(ctx, b.client(15*time.Second), b.restScheduler, b.token, b.discordChannelID, map[string]any{"content": text})
	receipt := channels.DeliveryReceipt{ChannelID: b.channelID, Provider: "discord", Attempts: 1, CreatedAt: time.Now()}
	if msgID != "" {
		receipt.MessageID = "discord-" + msgID
	}
	if err != nil {
		receipt.Status = channels.DeliveryFailed
		receipt.Error = err.Error()
		return receipt, err
	}
	receipt.Status = channels.DeliveryDelivered
	receipt.DeliveredAt = time.Now()
	return receipt, nil
}

// SendMedia delivers the shared direct text/media outbound contract as one
// Discord message: image media become image embeds (mirroring the
// discord.send_media gateway method) and other media are linked in the
// message content. Media are validated against the central gateway limits.
func (b *discordBot) SendMedia(ctx context.Context, payload sdk.DirectTextMediaPayload) error {
	if err := channelmedia.Validate(payload.Media, channels.MediaLimits{}); err != nil {
		return fmt.Errorf("discord %s: %w", b.channelID, err)
	}
	if len(payload.Media) == 0 {
		return b.Send(ctx, payload.Text)
	}
	channelID := strings.TrimSpace(payload.To)
	if channelID == "" {
		channelID = b.discordChannelID
	}
	content := payload.Text
	embeds := make([]map[string]any, 0, len(payload.Media))
	for _, item := range payload.Media {
		if channelmedia.Kind(item) == channelmedia.KindImage && channelmedia.IsHTTPURL(item.Path) {
			embeds = append(embeds, map[string]any{"url": item.Path, "image": map[string]any{"url": item.Path}})
			continue
		}
		if strings.TrimSpace(content) != "" {
			content += "\n"
		}
		content += item.Path
	}
	body := map[string]any{"content": content}
	if len(embeds) > 0 {
		body["embeds"] = embeds
	}
	_, err := sendDiscordPayloadWithClient(ctx, b.client(15*time.Second), b.restScheduler, b.token, channelID, body)
	if err != nil {
		return fmt.Errorf("discord %s: media send: %w", b.channelID, err)
	}
	return nil
}

func (b *discordBot) DeleteMessage(ctx context.Context, eventID string) error {
	msgID := strings.TrimPrefix(eventID, "discord-")
	apiURL := fmt.Sprintf("%s/channels/%s/messages/%s", discordAPIBase, b.discordChannelID, msgID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", b.token)
	resp, err := discordDo(ctx, b.client(15*time.Second), b.restScheduler, req)
	if err != nil {
		return fmt.Errorf("discord deleteMessage: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("discord deleteMessage: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

func (b *discordBot) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
		if b.cancel != nil {
			b.cancel()
			<-b.stopped
		}
	})
}

// ─── TypingHandle ─────────────────────────────────────────────────────────────

// SendTyping triggers the typing indicator in the configured Discord channel.
func (b *discordBot) SendTyping(ctx context.Context, _ int) error {
	apiURL := fmt.Sprintf("%s/channels/%s/typing", discordAPIBase, b.discordChannelID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", b.token)
	resp, err := discordDo(ctx, b.client(10*time.Second), b.restScheduler, req)
	if err != nil {
		return fmt.Errorf("discord sendTyping: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("discord sendTyping: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

// ─── ReactionHandle ──────────────────────────────────────────────────────────

// AddReaction adds an emoji reaction to a message.
// eventID must be of the form "discord-{message_id}".
func (b *discordBot) AddReaction(ctx context.Context, eventID, emoji string) error {
	msgID := strings.TrimPrefix(eventID, "discord-")
	apiURL := fmt.Sprintf("%s/channels/%s/messages/%s/reactions/%s/@me",
		discordAPIBase, b.discordChannelID, msgID, url.PathEscape(emoji))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, apiURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", b.token)
	resp, err := discordDo(ctx, b.client(10*time.Second), b.restScheduler, req)
	if err != nil {
		return fmt.Errorf("discord addReaction: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("discord addReaction: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

// RemoveReaction removes the bot's emoji reaction from a message.
func (b *discordBot) RemoveReaction(ctx context.Context, eventID, emoji string) error {
	msgID := strings.TrimPrefix(eventID, "discord-")
	apiURL := fmt.Sprintf("%s/channels/%s/messages/%s/reactions/%s/@me",
		discordAPIBase, b.discordChannelID, msgID, url.PathEscape(emoji))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", b.token)
	resp, err := discordDo(ctx, b.client(10*time.Second), b.restScheduler, req)
	if err != nil {
		return fmt.Errorf("discord removeReaction: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("discord removeReaction: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

// ─── EditHandle ──────────────────────────────────────────────────────────────

// EditMessage replaces the content of a previously sent Discord message.
// eventID must be of the form "discord-{message_id}".
func (b *discordBot) EditMessage(ctx context.Context, eventID, newText string) error {
	msgID := strings.TrimPrefix(eventID, "discord-")
	apiURL := fmt.Sprintf("%s/channels/%s/messages/%s", discordAPIBase, b.discordChannelID, msgID)
	body, _ := json.Marshal(map[string]any{"content": newText})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, apiURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", b.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := discordDo(ctx, b.client(15*time.Second), b.restScheduler, req)
	if err != nil {
		return fmt.Errorf("discord editMessage: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("discord editMessage: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

// ─── ThreadHandle ────────────────────────────────────────────────────────────

// SendInThread posts a message to a Discord thread channel.
// threadID is the Discord channel ID of the thread (threads are channels in Discord).
func (b *discordBot) SendInThread(ctx context.Context, threadID, text string) error {
	_, err := sendDiscordPayloadWithClient(ctx, b.client(15*time.Second), b.restScheduler, b.token, threadID, map[string]any{"content": text})
	return err
}

type mediaFetcher func(context.Context, string, map[string]string, channels.SafeHTTPOptions) (channels.MediaBlob, error)

// ResolveMedia downloads an attachment only from Discord's public CDN.
func (b *discordBot) ResolveMedia(ctx context.Context, ref string) (channels.MediaBlob, error) {
	u, err := url.Parse(ref)
	if err != nil || u == nil || u.Scheme != "https" || u.User != nil || u.Port() != "" ||
		(!strings.EqualFold(u.Hostname(), "cdn.discordapp.com") && !strings.EqualFold(u.Hostname(), "media.discordapp.net")) ||
		!strings.HasPrefix(u.Path, "/attachments/") {
		return channels.MediaBlob{}, fmt.Errorf("discord: invalid CDN attachment reference")
	}
	fetch := b.mediaFetch
	if fetch == nil {
		fetch = channels.FetchSafe
	}
	return fetch(ctx, ref, nil, channels.SafeHTTPOptions{
		AllowedHosts: []string{"cdn.discordapp.com", "media.discordapp.net"}, MaxBytes: channels.DefaultMaxMediaBytes,
	})
}

// SendAudio uploads an ordinary Discord audio attachment.
func (b *discordBot) SendAudio(ctx context.Context, audio []byte, format string) error {
	return b.SendVoiceNote(ctx, audio, format, sdk.VoiceNoteMetadata{})
}

func (b *discordBot) SendVoiceNote(ctx context.Context, audio []byte, format string, metadata sdk.VoiceNoteMetadata) error {
	const maxBytes = 10 << 20
	if len(audio) == 0 || len(audio) > maxBytes {
		return fmt.Errorf("discord: audio must be between 1 and %d bytes", maxBytes)
	}
	format = strings.ToLower(strings.TrimSpace(format))
	mime := http.DetectContentType(audio)
	switch {
	case format == "mp3" && mime == "audio/mpeg":
	case format == "wav" && mime == "audio/wave":
	case format == "ogg" && mime == "application/ogg":
		mime = "audio/ogg"
	default:
		return fmt.Errorf("discord: unsupported or mismatched audio format %q (%s)", format, mime)
	}
	filename := "audio." + format
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	attachment := map[string]any{"id": 0, "filename": filename}
	payload := map[string]any{"attachments": []any{attachment}}
	if metadata.DurationSeconds > 0 && !math.IsInf(metadata.DurationSeconds, 0) && len(metadata.Waveform) > 0 && len(metadata.Waveform) <= 256 {
		payload["flags"] = 1 << 13
		attachment["duration_secs"] = metadata.DurationSeconds
		attachment["waveform"] = metadata.Waveform // encoding/json encodes []byte as base64.
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := writer.WriteField("payload_json", string(rawPayload)); err != nil {
		return err
	}
	headers := textproto.MIMEHeader{}
	headers.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files[0]"; filename=%q`, filename))
	headers.Set("Content-Type", mime)
	part, err := writer.CreatePart(headers)
	if err != nil {
		return err
	}
	if _, err := part.Write(audio); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/channels/%s/messages", discordAPIBase, b.discordChannelID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", b.token)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := discordDo(ctx, b.client(30*time.Second), b.restScheduler, req)
	if err != nil {
		return fmt.Errorf("discord audio: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("discord audio: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

func (b *discordBot) runGateway(ctx context.Context) {
	sdk.ReportChannelHealth(ctx, sdk.ChannelConnecting)
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		default:
		}
		// Resolve channel metadata (e.g. thread type) once so gateway MESSAGE_CREATE
		// handling can fall back to isThreadChannel without a REST poller.
		b.ensureChannelMetadata(ctx)
		err := b.gatewaySession(ctx)
		if websocket.IsCloseError(err, 4004) { // authentication failed
			sdk.ReportChannelHealth(ctx, sdk.ChannelAuthFailed)
		} else {
			sdk.ReportChannelTransportFailure(ctx, err)
		}
		if err != nil {
			log.Printf("discord gateway channel=%s disconnected: %v", b.channelID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff = min(backoff*2, 60*time.Second)
		}
	}
}

type discordGatewayEnvelope struct {
	Op int             `json:"op"`
	T  string          `json:"t,omitempty"`
	S  *int            `json:"s,omitempty"`
	D  json.RawMessage `json:"d"`
}

type discordGatewayHello struct {
	HeartbeatInterval int `json:"heartbeat_interval"`
}

type discordGatewayMessage struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id,omitempty"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp"`
	Type      int    `json:"type"`
	Author    *struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Bot      bool   `json:"bot"`
	} `json:"author"`
	MessageReference *struct {
		MessageID string `json:"message_id"`
		ChannelID string `json:"channel_id"`
		GuildID   string `json:"guild_id,omitempty"`
	} `json:"message_reference,omitempty"`
	Attachments []struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
	} `json:"attachments,omitempty"`
	Thread *struct {
		ID string `json:"id"`
	} `json:"thread,omitempty"`
}

func (b *discordBot) gatewaySession(ctx context.Context) error {
	gatewayURL := b.gatewayURL
	if gatewayURL == "" {
		gatewayURL = discordGatewayURL
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, gatewayURL, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	var seqMu sync.Mutex
	var seq *int
	writeHeartbeat := func() error {
		seqMu.Lock()
		defer seqMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteJSON(map[string]any{"op": 1, "d": seq})
	}
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return err
	}
	var hello discordGatewayEnvelope
	if err := json.Unmarshal(raw, &hello); err != nil {
		return err
	}
	if hello.Op != 10 {
		return fmt.Errorf("expected gateway HELLO op=10, got op=%d", hello.Op)
	}
	var helloData discordGatewayHello
	if err := json.Unmarshal(hello.D, &helloData); err != nil {
		return err
	}
	interval := time.Duration(helloData.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		interval = 45 * time.Second
	}

	identify := map[string]any{
		"op": 2,
		"d": map[string]any{
			"token":   strings.TrimPrefix(b.token, "Bot "),
			"intents": 1 << 9,
			"properties": map[string]string{
				"os":      "metiq",
				"browser": "metiq",
				"device":  "metiq",
			},
		},
	}
	if err := conn.WriteJSON(identify); err != nil {
		return err
	}

	heartbeatDone := make(chan struct{})
	sessionDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		defer close(heartbeatDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-b.done:
				return
			case <-sessionDone:
				return
			case <-ticker.C:
				if err := writeHeartbeat(); err != nil {
					return
				}
			}
		}
	}()
	defer func() {
		close(sessionDone)
		<-heartbeatDone
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.done:
			return nil
		default:
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var env discordGatewayEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return err
		}
		if env.S != nil {
			seqMu.Lock()
			seq = env.S
			seqMu.Unlock()
		}
		switch env.Op {
		case 0:
			switch env.T {
			case "READY", "RESUMED":
				sdk.ReportChannelHealth(ctx, sdk.ChannelConnected)
			case "MESSAGE_CREATE":
				b.handleGatewayMessage(env.D)
			case "INTERACTION_CREATE":
				b.handleGatewayInteraction(ctx, env.D)
			}
		case 1:
			if err := writeHeartbeat(); err != nil {
				return err
			}
		case 7, 9:
			return fmt.Errorf("gateway requested reconnect op=%d", env.Op)
		}
	}
}

func (b *discordBot) handleGatewayMessage(raw json.RawMessage) {
	var msg discordGatewayMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	if msg.ChannelID != b.discordChannelID {
		return
	}
	if msg.Author != nil && msg.Author.Bot {
		return
	}
	text := msg.Content
	mediaURL := ""
	mediaMIME := ""
	if len(msg.Attachments) > 0 {
		mediaURL = msg.Attachments[0].URL
		mediaMIME = msg.Attachments[0].ContentType
		if strings.TrimSpace(text) == "" {
			text = "[Discord attachment]"
		}
	}
	if strings.TrimSpace(text) == "" && mediaURL == "" {
		return
	}
	senderID := ""
	if msg.Author != nil {
		senderID = msg.Author.Username + "#" + msg.Author.ID
	}
	replyToEventID := ""
	if msg.MessageReference != nil && strings.TrimSpace(msg.MessageReference.MessageID) != "" {
		replyToEventID = "discord-" + strings.TrimSpace(msg.MessageReference.MessageID)
	}
	threadID := ""
	if msg.Thread != nil {
		threadID = msg.Thread.ID
	} else if b.isThreadChannel {
		threadID = b.discordChannelID
	}
	createdAt := int64(0)
	if ts, err := time.Parse(time.RFC3339Nano, msg.Timestamp); err == nil {
		createdAt = ts.Unix()
	}
	if msg.ID != "" && b.seen != nil && b.seen.Add(msg.ID) {
		return
	}
	var loadAttachment func(context.Context) (sdk.InboundAttachment, error)
	if mediaURL != "" {
		loadAttachment = func(ctx context.Context) (sdk.InboundAttachment, error) {
			blob, err := b.ResolveMedia(ctx, mediaURL)
			return sdk.InboundAttachment{MIME: blob.MIME, Data: blob.Data}, err
		}
	}
	b.onMessage(sdk.InboundChannelMessage{
		ChannelID:      b.channelID,
		SenderID:       senderID,
		Text:           text,
		EventID:        "discord-" + msg.ID,
		CreatedAt:      createdAt,
		ThreadID:       threadID,
		ReplyToEventID: replyToEventID,
		MediaURL:       mediaURL,
		MediaMIME:      mediaMIME,
		LoadAttachment: loadAttachment,
	})
}

type discordGatewayInteraction struct {
	ID        string `json:"id"`
	Token     string `json:"token"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id,omitempty"`
	Type      int    `json:"type"`
	Data      struct {
		Name    string `json:"name"`
		Options []struct {
			Name  string `json:"name"`
			Value any    `json:"value"`
		} `json:"options,omitempty"`
	} `json:"data"`
	Member *struct {
		User *struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
	} `json:"member,omitempty"`
	User *struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"user,omitempty"`
}

func (b *discordBot) handleGatewayInteraction(ctx context.Context, raw json.RawMessage) {
	var interaction discordGatewayInteraction
	if err := json.Unmarshal(raw, &interaction); err != nil {
		return
	}
	if interaction.ChannelID != "" && interaction.ChannelID != b.discordChannelID {
		return
	}
	name := strings.TrimSpace(interaction.Data.Name)
	if name == "" {
		return
	}
	parts := []string{"/" + name}
	for _, opt := range interaction.Data.Options {
		if opt.Name != "" {
			parts = append(parts, fmt.Sprintf("%s=%v", opt.Name, opt.Value))
		}
	}
	senderID := ""
	if interaction.Member != nil && interaction.Member.User != nil {
		senderID = interaction.Member.User.Username + "#" + interaction.Member.User.ID
	} else if interaction.User != nil {
		senderID = interaction.User.Username + "#" + interaction.User.ID
	}
	if b.onMessage != nil {
		b.onMessage(sdk.InboundChannelMessage{
			ChannelID: b.channelID,
			SenderID:  senderID,
			Text:      strings.Join(parts, " "),
			EventID:   "discord-interaction-" + interaction.ID,
		})
	}
	if interaction.ID != "" && interaction.Token != "" {
		_ = b.respondInteraction(ctx, interaction.ID, interaction.Token, "Command received.")
	}
}

func (b *discordBot) respondInteraction(ctx context.Context, interactionID, token, text string) error {
	apiURL := fmt.Sprintf("%s/interactions/%s/%s/callback", discordAPIBase, interactionID, token)
	body, _ := json.Marshal(map[string]any{"type": 4, "data": map[string]any{"content": text, "flags": 64}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := discordDo(ctx, b.client(10*time.Second), b.restScheduler, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("discord interaction callback: HTTP %d: %s", resp.StatusCode, raw)
	}
	return nil
}

func (b *discordBot) registerApplicationCommands(ctx context.Context) error {
	command := strings.TrimSpace(b.slashCommand)
	if command == "" {
		command = "metiq"
	}
	apiURL := fmt.Sprintf("%s/applications/%s/commands", discordAPIBase, b.applicationID)
	if b.guildID != "" {
		apiURL = fmt.Sprintf("%s/applications/%s/guilds/%s/commands", discordAPIBase, b.applicationID, b.guildID)
	}
	payload := map[string]any{
		"name":        command,
		"description": "Send a prompt or command to metiq",
		"options": []map[string]any{{
			"type":        3,
			"name":        "text",
			"description": "Prompt or command text",
			"required":    false,
		}},
	}
	_, err := discordRESTJSONWithClient(ctx, b.client(15*time.Second), b.restScheduler, b.token, http.MethodPost, apiURL, payload)
	return err
}

func discordRequiredAuth(params map[string]any, method string) (string, string, error) {
	token, _ := params["bot_token"].(string)
	channelID, _ := params["channel_id"].(string)
	if token == "" || channelID == "" {
		return "", "", fmt.Errorf("%s: bot_token and channel_id are required", method)
	}
	return token, channelID, nil
}

func discordSendRich(ctx context.Context, params map[string]any, method string, build func(string, map[string]any) (map[string]any, error)) (map[string]any, error) {
	token, channelID, err := discordRequiredAuth(params, method)
	if err != nil {
		return nil, err
	}
	text, _ := params["text"].(string)
	payload, err := build(text, params)
	if err != nil {
		return nil, err
	}
	msgID, err := sendDiscordPayload(ctx, token, channelID, payload)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "message_id": msgID}, nil
}

type discordRouteBuilder func(map[string]any) (string, map[string]any, error)

func discordArchivedThreadsMethod() sdk.GatewayMethod {
	return sdk.GatewayMethod{
		Method:      "discord.list_archived_threads",
		Description: "List one page of archived Discord threads with an explicit continuation cursor",
		Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			token, _, err := discordRequiredAuth(params, "discord.list_archived_threads")
			if err != nil {
				return nil, err
			}
			apiURL, _, err := discordArchivedThreadsRoute(params)
			if err != nil {
				return nil, err
			}
			response, err := discordRESTJSON(ctx, token, http.MethodGet, apiURL, nil)
			if err != nil {
				return nil, err
			}
			return normalizeDiscordArchivedThreads(response, params), nil
		},
	}
}

func discordArchivedThreadsRoute(params map[string]any) (string, map[string]any, error) {
	channelID, _ := params["channel_id"].(string)
	if channelID == "" {
		return "", nil, fmt.Errorf("discord.list_archived_threads: channel_id is required")
	}
	kind := strings.ToLower(strings.TrimSpace(stringParam(params, "kind")))
	if kind == "" {
		kind = "public"
	}
	if kind != "public" && kind != "private" {
		return "", nil, fmt.Errorf("discord.list_archived_threads: kind must be public or private")
	}
	u, _ := url.Parse(fmt.Sprintf("%s/channels/%s/threads/archived/%s", discordAPIBase, channelID, kind))
	query := u.Query()
	if before := strings.TrimSpace(stringParam(params, "before")); before != "" {
		query.Set("before", before)
	}
	if _, present := params["limit"]; present {
		limit, err := discordIntParam(params["limit"], 1, 100)
		if err != nil {
			return "", nil, fmt.Errorf("discord.list_archived_threads: limit %w", err)
		}
		query.Set("limit", fmt.Sprintf("%d", limit))
	}
	u.RawQuery = query.Encode()
	return u.String(), nil, nil
}

func normalizeDiscordArchivedThreads(response, params map[string]any) map[string]any {
	out := map[string]any{"ok": true, "result": response["result"], "complete": true, "has_more": false, "returned_count": 0, "source": "discord.threadList.archived"}
	query := map[string]any{"channel_id": stringParam(params, "channel_id"), "include_archived": true}
	for _, key := range []string{"guild_id", "kind", "before", "limit"} {
		if value, ok := params[key]; ok && value != "" {
			query[key] = value
		}
	}
	if query["kind"] == nil {
		query["kind"] = "public"
	}
	out["query"] = query
	record, _ := response["result"].(map[string]any)
	threads, _ := record["threads"].([]any)
	if threads == nil {
		threads = []any{}
	}
	hasMore, _ := record["has_more"].(bool)
	out["threads"] = threads
	out["has_more"] = hasMore
	out["complete"] = !hasMore
	out["returned_count"] = len(threads)
	if hasMore && len(threads) > 0 {
		last, _ := threads[len(threads)-1].(map[string]any)
		metadata, _ := last["thread_metadata"].(map[string]any)
		if timestamp, _ := metadata["archive_timestamp"].(string); strings.TrimSpace(timestamp) != "" {
			out["next_before"] = timestamp
		}
	}
	return out
}

func discordRenameThreadRoute(params map[string]any) (string, map[string]any, error) {
	threadID := strings.TrimSpace(stringParam(params, "thread_id"))
	name := strings.TrimSpace(stringParam(params, "name"))
	if threadID == "" || name == "" {
		return "", nil, fmt.Errorf("discord.rename_thread: thread_id and name are required")
	}
	return fmt.Sprintf("%s/channels/%s", discordAPIBase, threadID), map[string]any{"name": name}, nil
}

func discordReopenThreadRoute(params map[string]any) (string, map[string]any, bool, error) {
	threadID := strings.TrimSpace(stringParam(params, "thread_id"))
	if threadID == "" {
		return "", nil, false, fmt.Errorf("discord.reopen_thread: thread_id is required")
	}
	payload := map[string]any{"archived": false}
	unlock, _ := params["unlock"].(bool)
	if unlock {
		payload["locked"] = false
	}
	return fmt.Sprintf("%s/channels/%s", discordAPIBase, threadID), payload, unlock, nil
}

func discordReopenThreadMethod() sdk.GatewayMethod {
	return sdk.GatewayMethod{
		Method:      "discord.reopen_thread",
		Description: "Unarchive a Discord thread, optionally unlocking it when the bot has Manage Threads",
		Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			token, _, err := discordRequiredAuth(params, "discord.reopen_thread")
			if err != nil {
				return nil, err
			}
			apiURL, payload, unlock, err := discordReopenThreadRoute(params)
			if err != nil {
				return nil, err
			}
			threadID := strings.TrimSpace(stringParam(params, "thread_id"))
			result, err := discordRESTJSON(ctx, token, http.MethodPatch, apiURL, payload)
			if err != nil && strings.Contains(err.Error(), "HTTP 403") {
				action := "unarchive"
				if unlock {
					action = "unarchive and unlock"
				}
				return nil, fmt.Errorf("discord.reopen_thread: missing permission to %s thread %s: %w", action, threadID, err)
			}
			return result, err
		},
	}
}

func discordReactionUsersRoute(method string) discordRouteBuilder {
	return func(params map[string]any) (string, map[string]any, error) {
		channelID, messageID, emoji, err := discordReactionParams(params, method)
		if err != nil {
			return "", nil, err
		}
		u, _ := url.Parse(fmt.Sprintf("%s/channels/%s/messages/%s/reactions/%s", discordAPIBase, channelID, messageID, url.PathEscape(emoji)))
		if _, present := params["limit"]; present {
			limit, limitErr := discordIntParam(params["limit"], 1, 100)
			if limitErr != nil {
				return "", nil, fmt.Errorf("%s: limit %w", method, limitErr)
			}
			q := u.Query()
			q.Set("limit", fmt.Sprintf("%d", limit))
			u.RawQuery = q.Encode()
		}
		return u.String(), nil, nil
	}
}

func discordOwnReactionRoute(method string) discordRouteBuilder {
	return func(params map[string]any) (string, map[string]any, error) {
		channelID, messageID, emoji, err := discordReactionParams(params, method)
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("%s/channels/%s/messages/%s/reactions/%s/@me", discordAPIBase, channelID, messageID, url.PathEscape(emoji)), nil, nil
	}
}

func discordReactionParams(params map[string]any, method string) (string, string, string, error) {
	channelID := strings.TrimSpace(stringParam(params, "channel_id"))
	messageID := strings.TrimSpace(stringParam(params, "message_id"))
	emoji := strings.TrimSpace(stringParam(params, "emoji"))
	if channelID == "" || messageID == "" || emoji == "" {
		return "", "", "", fmt.Errorf("%s: channel_id, message_id, and emoji are required", method)
	}
	return channelID, messageID, emoji, nil
}

func discordListReactionsMethod() sdk.GatewayMethod {
	return sdk.GatewayMethod{
		Method:      "discord.list_reactions",
		Description: "List Discord reaction summaries and optionally users for one emoji",
		Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			token, _, err := discordRequiredAuth(params, "discord.list_reactions")
			if err != nil {
				return nil, err
			}
			apiURL, _, err := discordMessageRoute("discord.list_reactions")(params)
			if err != nil {
				return nil, err
			}
			messageResponse, err := discordRESTJSON(ctx, token, http.MethodGet, apiURL, nil)
			if err != nil {
				return nil, err
			}
			message, _ := messageResponse["result"].(map[string]any)
			reactions, _ := message["reactions"].([]any)
			if reactions == nil {
				reactions = []any{}
			}
			out := map[string]any{"ok": true, "reactions": reactions, "query": map[string]any{"channel_id": params["channel_id"], "message_id": params["message_id"]}}
			if emoji := strings.TrimSpace(stringParam(params, "emoji")); emoji != "" {
				reactionURL, _, routeErr := discordReactionUsersRoute("discord.list_reactions")(params)
				if routeErr != nil {
					return nil, routeErr
				}
				usersResponse, requestErr := discordRESTJSON(ctx, token, http.MethodGet, reactionURL, nil)
				if requestErr != nil {
					return nil, requestErr
				}
				out["users"] = usersResponse["result"]
			}
			return out, nil
		},
	}
}

func discordClearOwnReactionsMethod() sdk.GatewayMethod {
	return sdk.GatewayMethod{
		Method:      "discord.clear_own_reactions",
		Description: "Remove every reaction the current Discord bot added to a message",
		Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			token, _, err := discordRequiredAuth(params, "discord.clear_own_reactions")
			if err != nil {
				return nil, err
			}
			apiURL, _, err := discordMessageRoute("discord.clear_own_reactions")(params)
			if err != nil {
				return nil, err
			}
			messageResponse, err := discordRESTJSON(ctx, token, http.MethodGet, apiURL, nil)
			if err != nil {
				return nil, err
			}
			message, _ := messageResponse["result"].(map[string]any)
			reactions, _ := message["reactions"].([]any)
			removed := make([]string, 0)
			for _, raw := range reactions {
				summary, _ := raw.(map[string]any)
				mine, _ := summary["me"].(bool)
				if !mine {
					continue
				}
				emoji := discordEmojiFromSummary(summary)
				if emoji == "" {
					continue
				}
				deleteURL := fmt.Sprintf("%s/reactions/%s/@me", apiURL, url.PathEscape(emoji))
				if _, deleteErr := discordRESTJSON(ctx, token, http.MethodDelete, deleteURL, nil); deleteErr != nil {
					return nil, fmt.Errorf("discord.clear_own_reactions: failed removing %q after %v: %w", emoji, removed, deleteErr)
				}
				removed = append(removed, emoji)
			}
			return map[string]any{"ok": true, "removed": removed}, nil
		},
	}
}

func discordEmojiFromSummary(summary map[string]any) string {
	emoji, _ := summary["emoji"].(map[string]any)
	name, _ := emoji["name"].(string)
	id, _ := emoji["id"].(string)
	if name == "" {
		return ""
	}
	if id != "" {
		return name + ":" + id
	}
	return name
}

func discordIntParam(value any, minValue, maxValue int) (int, error) {
	var number int
	switch v := value.(type) {
	case int:
		number = v
	case float64:
		number = int(v)
		if float64(number) != v {
			return 0, fmt.Errorf("must be an integer")
		}
	default:
		return 0, fmt.Errorf("must be an integer")
	}
	if number < minValue || number > maxValue {
		return 0, fmt.Errorf("must be between %d and %d", minValue, maxValue)
	}
	return number, nil
}

func stringParam(params map[string]any, key string) string {
	value, _ := params[key].(string)
	return value
}

func discordRESTMethod(method, description, httpMethod string, build discordRouteBuilder) sdk.GatewayMethod {
	return sdk.GatewayMethod{
		Method:      method,
		Description: description,
		Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			token, _, err := discordRequiredAuth(params, method)
			if err != nil {
				return nil, err
			}
			apiURL, payload, err := build(params)
			if err != nil {
				return nil, err
			}
			return discordRESTJSON(ctx, token, httpMethod, apiURL, payload)
		},
	}
}

func discordGuildChannelsRoute(method string) discordRouteBuilder {
	return func(params map[string]any) (string, map[string]any, error) {
		guildID, _ := params["guild_id"].(string)
		if guildID == "" {
			return "", nil, fmt.Errorf("%s: guild_id is required", method)
		}
		return fmt.Sprintf("%s/guilds/%s/channels", discordAPIBase, guildID), nil, nil
	}
}

func discordChannelPayloadRoute(method string) discordRouteBuilder {
	return func(params map[string]any) (string, map[string]any, error) {
		channelID, _ := params["channel_id"].(string)
		if channelID == "" {
			return "", nil, fmt.Errorf("%s: channel_id is required", method)
		}
		payload := map[string]any{}
		for _, key := range []string{"name", "topic", "parent_id", "archived"} {
			if v, ok := params[key]; ok {
				payload[key] = v
			}
		}
		return fmt.Sprintf("%s/channels/%s", discordAPIBase, channelID), payload, nil
	}
}

func discordCreateThreadRoute(params map[string]any) (string, map[string]any, error) {
	channelID, _ := params["channel_id"].(string)
	messageID, _ := params["message_id"].(string)
	name, _ := params["name"].(string)
	if channelID == "" || strings.TrimSpace(name) == "" {
		return "", nil, fmt.Errorf("discord.create_thread: channel_id and name are required")
	}
	payload := map[string]any{"name": name, "auto_archive_duration": 1440}
	if duration, ok := params["auto_archive_duration"].(float64); ok {
		payload["auto_archive_duration"] = int(duration)
	} else if duration, ok := params["auto_archive_duration"].(int); ok {
		payload["auto_archive_duration"] = duration
	}
	if messageID != "" {
		return fmt.Sprintf("%s/channels/%s/messages/%s/threads", discordAPIBase, channelID, messageID), payload, nil
	}
	return fmt.Sprintf("%s/channels/%s/threads", discordAPIBase, channelID), payload, nil
}

func discordMessageRoute(method string) discordRouteBuilder {
	return func(params map[string]any) (string, map[string]any, error) {
		channelID, _ := params["channel_id"].(string)
		messageID, _ := params["message_id"].(string)
		if channelID == "" || messageID == "" {
			return "", nil, fmt.Errorf("%s: channel_id and message_id are required", method)
		}
		return fmt.Sprintf("%s/channels/%s/messages/%s", discordAPIBase, channelID, messageID), nil, nil
	}
}

func discordMessagePinRoute(method string) discordRouteBuilder {
	return func(params map[string]any) (string, map[string]any, error) {
		apiURL, _, err := discordMessageRoute(method)(params)
		if err != nil {
			return "", nil, err
		}
		return apiURL + "/pin", nil, nil
	}
}

func discordRESTJSON(ctx context.Context, token, method, apiURL string, payload map[string]any) (map[string]any, error) {
	return discordRESTJSONWithClient(ctx, &http.Client{Timeout: 15 * time.Second}, nil, token, method, apiURL, payload)
}

func discordRESTJSONWithClient(ctx context.Context, client *http.Client, scheduler *channels.RESTScheduler, token, method, apiURL string, payload map[string]any) (map[string]any, error) {
	var body io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := discordDo(ctx, client, scheduler, req)
	if err != nil {
		return nil, fmt.Errorf("discord API: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("discord API: HTTP %d: %s", resp.StatusCode, raw)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{"ok": true}, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("discord API: decode response: %w", err)
	}
	return map[string]any{"ok": true, "result": decoded}, nil
}

func sendDiscordPayload(ctx context.Context, token, channelID string, payload map[string]any) (string, error) {
	return sendDiscordPayloadWithClient(ctx, &http.Client{Timeout: 15 * time.Second}, nil, token, channelID, payload)
}

func sendDiscordPayloadWithClient(ctx context.Context, client *http.Client, scheduler *channels.RESTScheduler, token, channelID string, payload map[string]any) (string, error) {
	url := fmt.Sprintf("%s/channels/%s/messages", discordAPIBase, channelID)
	rawBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := discordDo(ctx, client, scheduler, req)
	if err != nil {
		return "", fmt.Errorf("discord sendMessage: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("discord sendMessage: HTTP %d: %s", resp.StatusCode, raw)
	}
	var result struct {
		ID string `json:"id"`
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		_ = json.Unmarshal(raw, &result)
	}
	return result.ID, nil
}

func discordDo(ctx context.Context, client *http.Client, scheduler *channels.RESTScheduler, req *http.Request) (*http.Response, error) {
	if scheduler == nil {
		scheduler = defaultDiscordRESTScheduler
	}
	return scheduler.Do(ctx, client, channels.DiscordRESTRoute(req.Method, req.URL.Path), req)
}

// sendDiscordMessage posts a message to a Discord channel via REST API.
func sendDiscordMessage(ctx context.Context, token, channelID, text string) error {
	_, err := sendDiscordPayload(ctx, token, channelID, map[string]any{"content": text})
	return err
}
