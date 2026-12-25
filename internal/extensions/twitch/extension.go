// Package twitch implements a Twitch chat channel extension for metiq
// using the Twitch IRC WebSocket gateway (wss://irc-ws.chat.twitch.tv:443).
//
// Registration: import _ "metiq/internal/extensions/twitch" in the daemon
// main.go to include this plugin in the binary.
//
// Config schema (under nostr_channels.<name>.config):
//
//	{
//	  "oauth_token":     "oauth:your-token",  // required: Twitch OAuth token with chat:read+chat:edit
//	  "nick":            "your_bot_nick",      // required: Twitch username of the bot account
//	  "channels":        ["#channelname"],     // required: Twitch channels to join (with # prefix)
//	  "allowed_senders": [],                   // optional: allowlist of Twitch usernames
//	  "require_mention": false                 // optional: only process messages that @mention the bot
//	}
//
// To add a Twitch channel to your metiq config:
//
//	"nostr_channels": {
//	  "twitch-main": {
//	    "kind": "twitch",
//	    "config": {
//	      "oauth_token": "oauth:YOUR_TOKEN",
//	      "nick":        "my_bot",
//	      "channels":    ["#mychannel"]
//	    }
//	  }
//	}
package twitch

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func init() {
	sdk.RegisterChannelConstructor("twitch", func() sdk.ChannelPlugin { return &TwitchPlugin{} })
}

const (
	twitchIRCAddr  = "irc-ws.chat.twitch.tv:6697"
	reconnectDelay = 5 * time.Second
	maxReconnects  = 20
)

var twitchDialTLS = func(ctx context.Context, addr string, cfg *tls.Config) (net.Conn, error) {
	return (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 15 * time.Second}, Config: cfg}).DialContext(ctx, "tcp", addr)
}

// TwitchPlugin is the factory for Twitch chat channel instances.
type TwitchPlugin struct {
	dial func(context.Context, string, *tls.Config) (net.Conn, error)
}

func (p *TwitchPlugin) ID() string   { return "twitch" }
func (p *TwitchPlugin) Type() string { return "Twitch" }

func (p *TwitchPlugin) ConfigSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"oauth_token": map[string]any{
				"type":        "string",
				"description": "Twitch OAuth token in the form 'oauth:YOUR_TOKEN'. Requires chat:read and chat:edit scopes.",
			},
			"nick": map[string]any{
				"type":        "string",
				"description": "Twitch username of the bot account (lowercase).",
			},
			"channels": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Twitch channel names to join, with # prefix (e.g. [\"#mychannel\"]).",
			},
			"allowed_senders": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional allowlist of Twitch usernames.",
			},
			"require_mention": map[string]any{
				"type":        "boolean",
				"description": "If true, only respond when the bot is @mentioned.",
			},
		},
		"required": []string{"oauth_token", "nick", "channels"},
	}
}

func (p *TwitchPlugin) Capabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{}
}

func (p *TwitchPlugin) GatewayMethods() []sdk.GatewayMethod { return nil }

func (p *TwitchPlugin) Connect(
	ctx context.Context,
	channelID string,
	cfg map[string]any,
	onMessage func(sdk.InboundChannelMessage),
) (sdk.ChannelHandle, error) {
	oauthToken, _ := cfg["oauth_token"].(string)
	nick, _ := cfg["nick"].(string)
	if oauthToken == "" || nick == "" {
		return nil, fmt.Errorf("twitch channel %q: oauth_token and nick are required", channelID)
	}

	var joinChannels []string
	if v, ok := cfg["channels"].([]interface{}); ok {
		for _, c := range v {
			if s, ok := c.(string); ok && s != "" {
				if !strings.HasPrefix(s, "#") {
					s = "#" + s
				}
				joinChannels = append(joinChannels, strings.ToLower(s))
			}
		}
	}
	if len(joinChannels) == 0 {
		return nil, fmt.Errorf("twitch channel %q: at least one channel is required", channelID)
	}

	allowedSenders := map[string]bool{}
	if v, ok := cfg["allowed_senders"].([]interface{}); ok {
		for _, s := range v {
			if e, ok := s.(string); ok && e != "" {
				allowedSenders[strings.ToLower(e)] = true
			}
		}
	}

	requireMention, _ := cfg["require_mention"].(bool)

	runCtx, cancel := context.WithCancel(ctx)
	bot := &twitchBot{
		dial: p.dial, cancel: cancel, done: make(chan struct{}), seen: channels.NewSeenCache(),
		channelID:      channelID,
		oauthToken:     oauthToken,
		nick:           strings.ToLower(nick),
		joinChannels:   joinChannels,
		allowedSenders: allowedSenders,
		requireMention: requireMention,
		onMessage:      onMessage,
		ctx:            runCtx,
	}

	go bot.run()
	return bot, nil
}

// ─── Bot ──────────────────────────────────────────────────────────────────────

type twitchBot struct {
	channelID      string
	oauthToken     string
	nick           string
	joinChannels   []string
	allowedSenders map[string]bool
	requireMention bool
	onMessage      func(sdk.InboundChannelMessage)
	ctx            context.Context
	dial           func(context.Context, string, *tls.Config) (net.Conn, error)
	cancel         context.CancelFunc
	done           chan struct{}
	writeMu        sync.Mutex
	seen           *channels.SeenCache

	mu         sync.Mutex
	conn       net.Conn
	replyRooms map[string]string // sender's most recent joined room
}

func (b *twitchBot) ID() string { return b.channelID }

func (b *twitchBot) Close() {
	if b.cancel != nil {
		b.cancel()
		<-b.done
	}
}

// run maintains the IRC connection with reconnect logic.
func (b *twitchBot) run() {
	defer close(b.done)
	sdk.ReportChannelHealth(b.ctx, sdk.ChannelConnecting)
	reconnects := 0
	backoff := reconnectDelay
	for {
		select {
		case <-b.ctx.Done():
			return
		default:
		}
		err := b.connect()
		sdk.ReportChannelTransportFailure(b.ctx, err)
		if err != nil {
			log.Printf("twitch channel=%s connect error: %v", b.channelID, err)
		}
		reconnects++
		if reconnects >= maxReconnects {
			log.Printf("twitch channel=%s max reconnects reached, giving up", b.channelID)
			return
		}
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(backoff):
			backoff = min(backoff*2, time.Minute)
		}
	}
}

func (b *twitchBot) connect() error {
	tlsCfg := &tls.Config{ServerName: "irc-ws.chat.twitch.tv"}
	dial := b.dial
	if dial == nil {
		dial = twitchDialTLS
	}
	conn, err := dial(b.ctx, twitchIRCAddr, tlsCfg)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	stop := context.AfterFunc(b.ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	defer func() {
		conn.Close()
		b.mu.Lock()
		b.conn = nil
		b.mu.Unlock()
	}()

	// Handshake.
	for _, line := range []string{
		"CAP REQ :twitch.tv/tags twitch.tv/commands",
		"PASS " + b.oauthToken,
		"NICK " + b.nick,
	} {
		if _, err := fmt.Fprintf(conn, "%s\r\n", line); err != nil {
			return err
		}
	}

	// Join channels after receiving 001 (welcome).
	scanner := bufio.NewScanner(conn)
	joined := false

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "PING") {
			if err := b.writeLine(b.ctx, conn, "PONG"+strings.TrimPrefix(line, "PING")); err != nil {
				return err
			}
			continue
		}
		if line == ":tmi.twitch.tv NOTICE * :Login authentication failed" || line == ":tmi.twitch.tv NOTICE * :Improperly formatted auth" {
			return sdk.ErrChannelAuthentication
		}
		// Join after welcome.
		if fields := strings.Fields(line); !joined && len(fields) > 1 && fields[1] == "001" {
			for _, ch := range b.joinChannels {
				if err := b.writeLine(b.ctx, conn, "JOIN "+ch); err != nil {
					return err
				}
			}
			joined = true
			b.mu.Lock()
			b.conn = conn
			b.mu.Unlock()
			sdk.ReportChannelHealth(b.ctx, sdk.ChannelConnected)
			log.Printf("twitch channel=%s joined %v", b.channelID, b.joinChannels)
			continue
		}
		b.handleLine(line)
	}
	return scanner.Err()
}

// handleLine parses a Twitch IRC PRIVMSG line.
// Example: @badge-info=...;display-name=User :user!user@user.tmi.twitch.tv PRIVMSG #channel :hello
func (b *twitchBot) handleLine(line string) {
	// Strip optional @tags prefix.
	tags := ""
	if strings.HasPrefix(line, "@") {
		idx := strings.Index(line, " ")
		if idx < 0 {
			return
		}
		tags = line[1:idx]
		line = line[idx+1:]
	}
	eventID := ""
	for _, tag := range strings.Split(tags, ";") {
		if id, ok := strings.CutPrefix(tag, "id="); ok {
			eventID = id
			break
		}
	}

	parts := strings.SplitN(line, " ", 4)
	if len(parts) < 4 {
		return
	}
	// parts[0] = :nick!nick@nick.tmi.twitch.tv
	// parts[1] = PRIVMSG
	// parts[2] = #channel
	// parts[3] = :text
	if parts[1] != "PRIVMSG" {
		return
	}

	nick := parts[0]
	if strings.HasPrefix(nick, ":") {
		nick = nick[1:]
	}
	if idx := strings.Index(nick, "!"); idx >= 0 {
		nick = nick[:idx]
	}
	nick = strings.ToLower(nick)

	// Skip own messages.
	if nick == b.nick {
		return
	}

	text := parts[3]
	if strings.HasPrefix(text, ":") {
		text = text[1:]
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}

	if b.requireMention && !strings.Contains(strings.ToLower(text), "@"+b.nick) {
		return
	}

	if len(b.allowedSenders) > 0 && !b.allowedSenders[nick] {
		return
	}

	channel := strings.ToLower(parts[2])
	if len(b.joinChannels) != 0 && !slices.Contains(b.joinChannels, channel) {
		return
	}
	if eventID != "" && b.seen != nil && b.seen.Add(eventID) {
		return
	}
	b.mu.Lock()
	if b.replyRooms == nil {
		b.replyRooms = make(map[string]string)
	}
	if _, exists := b.replyRooms[nick]; !exists && len(b.replyRooms) >= 1024 {
		for sender := range b.replyRooms {
			delete(b.replyRooms, sender)
			break
		}
	}
	b.replyRooms[nick] = channel
	b.mu.Unlock()
	b.onMessage(sdk.InboundChannelMessage{
		ChannelID: b.channelID,
		SenderID:  nick,
		Text:      text,
		ThreadID:  channel,
		EventID:   eventID,
	})
}

// Send sends a PRIVMSG to all joined channels.
func (b *twitchBot) Send(ctx context.Context, text string) error {
	// Twitch limits messages to 500 chars; truncate gracefully.
	if len(text) > 500 {
		text = text[:497] + "…"
	}
	if len(b.joinChannels) == 0 {
		return fmt.Errorf("twitch: no channels joined")
	}
	// The daemon normally supplies a sender ID, not a room name.
	target := b.joinChannels[0]
	replyTo := sdk.ChannelReplyTarget(ctx)
	b.mu.Lock()
	if strings.HasPrefix(replyTo, "#") {
		target = replyTo
	} else if room := b.replyRooms[strings.ToLower(replyTo)]; room != "" {
		target = room
	}
	conn := b.conn
	b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if conn == nil {
		return fmt.Errorf("twitch: not connected")
	}
	return b.writeLine(ctx, conn, fmt.Sprintf("PRIVMSG %s :%s", target, text))
}

func (b *twitchBot) writeLine(ctx context.Context, conn net.Conn, line string) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetWriteDeadline(deadline)
	_, err := fmt.Fprintf(conn, "%s\r\n", line)
	return err
}
