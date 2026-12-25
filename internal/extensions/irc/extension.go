// Package irc implements an IRC channel extension for metiq.
//
// Registration: import _ "metiq/internal/extensions/irc" in the daemon
// main.go to include this plugin in the binary.
//
// Config schema (under nostr_channels.<name>.config):
//
//	{
//	  "host":            "irc.libera.chat",   // required
//	  "port":            6697,                // default 6697 (TLS) or 6667 (plain)
//	  "tls":             true,                // default true
//	  "nick":            "swarmbot",          // required
//	  "username":        "swarmbot",          // defaults to nick
//	  "realname":        "Metiq Agent",    // defaults to nick
//	  "password":        "",                  // NickServ password (optional)
//	  "channels":        ["#general"],        // required: channels to join
//	  "allowed_senders": [],                  // optional: allowlist of nicks
//	  "poll_interval_s": 0                    // unused (event-driven)
//	}
//
// To add an IRC channel to your metiq config:
//
//	"nostr_channels": {
//	  "libera-general": {
//	    "kind": "irc",
//	    "channel_id": "#general",
//	    "config": {
//	      "host": "irc.libera.chat",
//	      "nick": "mybot",
//	      "channels": ["#general"],
//	      "password": "s3cr3t"
//	    }
//	  }
//	}
package irc

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"metiq/internal/plugins/sdk"
)

func init() {
	sdk.RegisterChannelConstructor("irc", func() sdk.ChannelPlugin { return &IRCPlugin{} })
}

// IRCPlugin is the factory for IRC channel instances.
type IRCPlugin struct {
	dial func(context.Context, string) (net.Conn, error)
}

func (p *IRCPlugin) ID() string   { return "irc" }
func (p *IRCPlugin) Type() string { return "IRC" }

func (p *IRCPlugin) ConfigSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"host":            map[string]any{"type": "string", "description": "IRC server hostname."},
			"port":            map[string]any{"type": "integer", "description": "IRC server port. Default 6697 (TLS) or 6667 (plain)."},
			"tls":             map[string]any{"type": "boolean", "description": "Use TLS. Default true."},
			"nick":            map[string]any{"type": "string", "description": "Bot nick name."},
			"username":        map[string]any{"type": "string", "description": "IRC username (ident). Defaults to nick."},
			"realname":        map[string]any{"type": "string", "description": "IRC realname. Defaults to nick."},
			"password":        map[string]any{"type": "string", "description": "NickServ password for identification."},
			"channels":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "IRC channels to join on connect."},
			"allowed_senders": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional nick allowlist."},
		},
		"required": []string{"host", "nick", "channels"},
	}
}

func (p *IRCPlugin) Capabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{MultiAccount: true}
}

func (p *IRCPlugin) Connect(
	ctx context.Context,
	channelID string,
	cfg map[string]any,
	onMessage func(sdk.InboundChannelMessage),
) (sdk.ChannelHandle, error) {
	host, _ := cfg["host"].(string)
	nick, _ := cfg["nick"].(string)
	if host == "" || nick == "" {
		return nil, fmt.Errorf("irc channel %q: host and nick are required", channelID)
	}

	useTLS := true
	if v, ok := cfg["tls"].(bool); ok {
		useTLS = v
	}

	defaultPort := 6697
	if !useTLS {
		defaultPort = 6667
	}
	port := defaultPort
	switch v := cfg["port"].(type) {
	case float64:
		port = int(v)
	case int:
		port = v
	}

	username, _ := cfg["username"].(string)
	if username == "" {
		username = nick
	}
	realname, _ := cfg["realname"].(string)
	if realname == "" {
		realname = nick
	}
	password, _ := cfg["password"].(string)

	var ircChannels []string
	switch v := cfg["channels"].(type) {
	case []interface{}:
		for _, ch := range v {
			if s, ok := ch.(string); ok && s != "" {
				ircChannels = append(ircChannels, s)
			}
		}
	case []string:
		ircChannels = v
	}
	if len(ircChannels) == 0 {
		return nil, fmt.Errorf("irc channel %q: at least one channel to join is required", channelID)
	}

	allowedSenders := map[string]bool{}
	switch v := cfg["allowed_senders"].(type) {
	case []interface{}:
		for _, s := range v {
			if nick, ok := s.(string); ok && nick != "" {
				allowedSenders[strings.ToLower(nick)] = true
			}
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	bot := &ircBot{
		dial: p.dial, cancel: cancel, stopped: make(chan struct{}),
		channelID:      channelID,
		host:           host,
		port:           port,
		useTLS:         useTLS,
		nick:           nick,
		username:       username,
		realname:       realname,
		password:       password,
		ircChannels:    ircChannels,
		allowedSenders: allowedSenders,
		replyTargets:   map[string]string{},
		onMessage:      onMessage,
		done:           make(chan struct{}),
	}

	if err := bot.connect(runCtx); err != nil {
		cancel()
		bot.closeConn()
		return nil, fmt.Errorf("irc channel %q: connect: %w", channelID, err)
	}

	go func() { defer close(bot.stopped); bot.run(runCtx) }()
	log.Printf("irc: connected to %s:%d as %s, joined %v", host, port, nick, ircChannels)
	return bot, nil
}

// ─── Bot implementation ───────────────────────────────────────────────────────

const ircMaxLineLen = 450

// ircMaxReplyTargets bounds the per-sender origin map; a sender evicted past
// this cap is answered by DM until they speak again.
const ircMaxReplyTargets = 1024

type ircBot struct {
	dial           func(context.Context, string) (net.Conn, error)
	cancel         context.CancelFunc
	stopped        chan struct{}
	closeOnce      sync.Once
	mu             sync.Mutex
	channelID      string
	host           string
	port           int
	useTLS         bool
	nick           string
	username       string
	realname       string
	password       string
	ircChannels    []string
	allowedSenders map[string]bool
	// replyTargets maps a lowercased sender nick to the IRC target its most
	// recent message arrived on: the channel name, or the nick itself for DMs.
	replyTargets map[string]string
	onMessage    func(sdk.InboundChannelMessage)
	conn         net.Conn
	writer       *bufio.Writer
	done         chan struct{}
}

func (b *ircBot) ID() string { return b.channelID }

func (b *ircBot) connect(ctx context.Context) error {
	addr := fmt.Sprintf("%s:%d", b.host, b.port)
	var conn net.Conn
	var err error
	if b.dial != nil {
		conn, err = b.dial(ctx, addr)
	} else if b.useTLS {
		dialer := &tls.Dialer{Config: &tls.Config{ServerName: b.host}}
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	} else {
		d := &net.Dialer{}
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}

	b.mu.Lock()
	if ctx.Err() != nil {
		b.mu.Unlock()
		conn.Close()
		return ctx.Err()
	}
	b.conn = conn
	b.writer = bufio.NewWriter(conn)
	b.mu.Unlock()

	// Register with the server.
	if b.password != "" {
		if err := b.send("PASS " + b.password); err != nil {
			return err
		}
	}
	if err := b.send(fmt.Sprintf("NICK %s", b.nick)); err != nil {
		return err
	}
	return b.send(fmt.Sprintf("USER %s 0 * :%s", b.username, b.realname))
}

func (b *ircBot) send(line string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.writer == nil {
		return fmt.Errorf("irc: not connected")
	}
	if b.conn != nil {
		_ = b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	}
	if _, err := fmt.Fprintf(b.writer, "%s\r\n", line); err != nil {
		return err
	}
	return b.writer.Flush()
}

// Send replies where the reply-target sender last spoke (channel or DM). A
// target with no recorded origin is used verbatim; with no target at all the
// first configured channel is used.
func (b *ircBot) Send(ctx context.Context, text string) error {
	return b.sendPrivmsg(b.resolveTarget(sdk.ChannelReplyTarget(ctx)), text)
}

func (b *ircBot) resolveTarget(replyTarget string) string {
	replyTarget = strings.TrimSpace(replyTarget)
	if replyTarget == "" {
		return b.ircChannels[0]
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if origin, ok := b.replyTargets[strings.ToLower(replyTarget)]; ok {
		return origin
	}
	return replyTarget
}

func (b *ircBot) rememberReplyTarget(nick, target string) {
	key := strings.ToLower(nick)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.replyTargets[key]; !ok && len(b.replyTargets) >= ircMaxReplyTargets {
		for evict := range b.replyTargets {
			delete(b.replyTargets, evict)
			break
		}
	}
	b.replyTargets[key] = target
}

func (b *ircBot) sendPrivmsg(target, text string) error {
	prefix := fmt.Sprintf("PRIVMSG %s :", target)
	maxBody := ircMaxLineLen - len(prefix)
	for len(text) > 0 {
		chunk := text
		if len(chunk) > maxBody {
			// Split at a space boundary if possible.
			split := maxBody
			for split > 0 && text[split] != ' ' {
				split--
			}
			if split == 0 {
				split = maxBody
			}
			chunk = text[:split]
			text = strings.TrimSpace(text[split:])
		} else {
			text = ""
		}
		if err := b.send(prefix + chunk); err != nil {
			return err
		}
	}
	return nil
}

func (b *ircBot) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
		if b.cancel != nil {
			b.cancel()
		}
		b.closeConn()
		if b.stopped != nil {
			<-b.stopped
		}
	})
}

func (b *ircBot) run(ctx context.Context) {
	sdk.ReportChannelHealth(ctx, sdk.ChannelConnecting)
	stop := context.AfterFunc(ctx, b.closeConn)
	defer stop()
	defer b.closeConn()
	backoff := 250 * time.Millisecond
	for {
		if b.readLoop(ctx) {
			return
		}
		b.closeConn()
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		case <-time.After(backoff):
		}
		if err := b.connect(ctx); err != nil {
			b.closeConn()
			log.Printf("irc: reconnect failed for channel %s: %v", b.channelID, err)
			if backoff < 60*time.Second {
				backoff *= 2
				if backoff > 60*time.Second {
					backoff = 60 * time.Second
				}
			}
			continue
		}
		backoff = 250 * time.Millisecond
		log.Printf("irc: reconnected channel %s to %s:%d", b.channelID, b.host, b.port)
	}
}

func (b *ircBot) closeConn() {
	b.mu.Lock()
	if b.conn != nil {
		_ = b.conn.Close()
		b.conn = nil
		b.writer = nil
	}
	b.mu.Unlock()
}

func (b *ircBot) readLoop(ctx context.Context) (stop bool) {
	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	if conn == nil {
		return false
	}
	scanner := bufio.NewScanner(conn)
	joined := false
	for {
		select {
		case <-ctx.Done():
			return true
		case <-b.done:
			return true
		default:
		}
		if !scanner.Scan() {
			if ctx.Err() == nil {
				sdk.ReportChannelTransportFailure(ctx, scanner.Err())
				log.Printf("irc: connection lost for channel %s: %v", b.channelID, scanner.Err())
			}
			return false
		}
		line := scanner.Text()
		if fields := strings.Fields(line); len(fields) > 1 && fields[1] == "464" {
			sdk.ReportChannelHealth(ctx, sdk.ChannelAuthFailed)
			return false
		}
		wasJoined := joined
		b.handleLine(line, &joined)
		if joined && !wasJoined {
			sdk.ReportChannelHealth(ctx, sdk.ChannelConnected)
		}
	}
}

// parsePrefix extracts the nick from a ":nick!user@host" prefix.
func parsePrefix(prefix string) string {
	prefix = strings.TrimPrefix(prefix, ":")
	if idx := strings.Index(prefix, "!"); idx >= 0 {
		return prefix[:idx]
	}
	return prefix
}

func (b *ircBot) handleLine(line string, joined *bool) {
	if strings.HasPrefix(line, "PING") {
		// A failed PONG write surfaces as a read error in serveConn's loop.
		_ = b.send("PONG" + strings.TrimPrefix(line, "PING"))
		return
	}

	parts := strings.SplitN(line, " ", 4)
	if len(parts) < 2 {
		return
	}

	// Numeric 001 (RPL_WELCOME) — server accepted our registration.
	if len(parts) >= 2 && parts[1] == "001" && !*joined {
		*joined = true
		// Authenticate with NickServ if password set (SASL is not used).
		// The password was already sent as PASS, so NickServ may already be handled.
		// Join configured channels.
		for _, ch := range b.ircChannels {
			if err := b.send("JOIN " + ch); err != nil {
				log.Printf("irc: join %s failed for channel %s: %v", ch, b.channelID, err)
			}
		}
		return
	}

	// PRIVMSG handling.
	if len(parts) >= 4 && parts[1] == "PRIVMSG" {
		senderNick := parsePrefix(parts[0])
		target := parts[2]
		text := strings.TrimPrefix(parts[3], ":")

		// Skip our own messages.
		if strings.EqualFold(senderNick, b.nick) {
			return
		}

		// Allowlist check.
		if len(b.allowedSenders) > 0 && !b.allowedSenders[strings.ToLower(senderNick)] {
			return
		}

		// Replies go back to the channel the message arrived on, or to the
		// sender for DMs. DMs carry a "dm:" thread so they get their own
		// session and are recognised as direct scope for pairing.
		replyTo, threadID := target, ""
		if !strings.HasPrefix(target, "#") && !strings.HasPrefix(target, "&") {
			replyTo, threadID = senderNick, "dm:"+senderNick
		}
		b.rememberReplyTarget(senderNick, replyTo)

		b.onMessage(sdk.InboundChannelMessage{
			ChannelID: b.channelID,
			SenderID:  senderNick,
			ThreadID:  threadID,
			Text:      text,
		})
	}
}
