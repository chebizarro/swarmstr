// Package bluebubbles implements a BlueBubbles (iMessage) channel extension for metiq.
//
// BlueBubbles is a self-hosted iMessage relay server.  This plugin receives new
// messages event-driven via the BlueBubbles Socket.IO push endpoint
// (Engine.IO v4 over WebSocket, "new-message" events) and sends replies via the
// REST API. After every (re)connect it fetches, via REST, the messages that
// arrived while the socket was down. REST polling is disabled by default and
// requires allow_polling=true.
//
// Registration: import _ "metiq/internal/extensions/bluebubbles" in the
// daemon main.go to include this plugin in the binary.
//
// Config schema (under nostr_channels.<name>.config):
//
//	{
//	  "server_url":      "http://192.168.1.10:1234",  // required: BlueBubbles server base URL
//	  "password":        "secret",                    // required: server password
//	  "chat_guid":       "iMessage;-;+11234567890",   // required: iMessage chat GUID
//	  "allow_polling":   false,                         // explicit opt-in REST fallback
//	  "allowed_senders": []                           // optional: handle/number allowlist
//	}
//
// No inbound webhook endpoint is required — the plugin opens an outbound
// Socket.IO WebSocket to the BlueBubbles server for inbound push. REST polling
// requires explicit allow_polling opt-in. Outbound sends use REST.
package bluebubbles

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"metiq/internal/extensions/channelmedia"
	"metiq/internal/extensions/streamfallback"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func init() {
	sdk.RegisterChannelConstructor("bluebubbles", func() sdk.ChannelPlugin { return &BlueBubblesPlugin{} })
}

// BlueBubblesPlugin is the factory for BlueBubbles channel instances.
type BlueBubblesPlugin struct{}

func (p *BlueBubblesPlugin) ID() string   { return "bluebubbles" }
func (p *BlueBubblesPlugin) Type() string { return "BlueBubbles" }

func (p *BlueBubblesPlugin) ConfigSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"server_url": map[string]any{
				"type":        "string",
				"description": "Base URL of the BlueBubbles server, e.g. http://192.168.1.10:1234.",
			},
			"password": map[string]any{
				"type":        "string",
				"description": "BlueBubbles server password.",
			},
			"chat_guid": map[string]any{
				"type":        "string",
				"description": "iMessage chat GUID, e.g. iMessage;-;+11234567890 or iMessage;+;chatroom-uuid.",
			},
			"allow_polling": map[string]any{
				"type":        "boolean",
				"description": "Explicitly allow REST message polling if Socket.IO push is unavailable. Default false.",
			},
			"allowed_senders": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional allowlist of sender handles.",
			},
		},
		"required": []string{"server_url", "password", "chat_guid"},
	}
}

func (p *BlueBubblesPlugin) Capabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{Typing: true, Reactions: true, Media: true, DirectTextMedia: true, MultiAccount: true}
}

func (p *BlueBubblesPlugin) GatewayMethods() []sdk.GatewayMethod {
	return GatewayMethodsFor("bluebubbles", "bluebubbles")
}

// GatewayMethodsFor exposes the implementation-backed BlueBubbles action
// surface under a provider-specific method prefix. The imessage facade uses
// this to provide identical actions while preserving account resolution for
// imessage-configured accounts.
func GatewayMethodsFor(provider, prefix string) []sdk.GatewayMethod {
	return channels.AccountScopedGatewayMethods(provider, []sdk.GatewayMethod{
		{
			Method:      prefix + ".send",
			Description: "Send an iMessage text through BlueBubbles",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				text, _ := params["text"].(string)
				if strings.TrimSpace(text) == "" {
					return nil, fmt.Errorf("text is required")
				}
				bot, err := blueBubblesActionBot(params)
				if err != nil {
					return nil, err
				}
				if err := bot.Send(ctx, text); err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "chat_guid": bot.chatGUID}, nil
			},
		},
		{
			Method:      prefix + ".add_reaction",
			Description: "Add an iMessage Tapback through BlueBubbles",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				return blueBubblesReactionAction(ctx, params, false)
			},
		},
		{
			Method:      prefix + ".remove_reaction",
			Description: "Remove an iMessage Tapback through BlueBubbles",
			Handle: func(ctx context.Context, params map[string]any) (map[string]any, error) {
				return blueBubblesReactionAction(ctx, params, true)
			},
		},
	})
}

func blueBubblesActionBot(params map[string]any) (*bbBot, error) {
	serverURL, _ := params["server_url"].(string)
	password, _ := params["password"].(string)
	chatGUID, _ := params["chat_guid"].(string)
	if serverURL == "" || password == "" || chatGUID == "" {
		return nil, fmt.Errorf("server_url, password, and chat_guid are required")
	}
	return &bbBot{
		serverURL:  strings.TrimRight(serverURL, "/"),
		password:   password,
		chatGUID:   chatGUID,
		httpClient: &http.Client{Timeout: 20 * time.Second},
	}, nil
}

func blueBubblesReactionAction(ctx context.Context, params map[string]any, remove bool) (map[string]any, error) {
	eventID, _ := params["event_id"].(string)
	reaction, _ := params["reaction"].(string)
	if eventID == "" || reaction == "" {
		return nil, fmt.Errorf("event_id and reaction are required")
	}
	bot, err := blueBubblesActionBot(params)
	if err != nil {
		return nil, err
	}
	if remove {
		err = bot.RemoveReaction(ctx, eventID, reaction)
	} else {
		err = bot.AddReaction(ctx, eventID, reaction)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "event_id": eventID, "reaction": reaction, "removed": remove}, nil
}

func (p *BlueBubblesPlugin) Connect(
	ctx context.Context,
	channelID string,
	cfg map[string]any,
	onMessage func(sdk.InboundChannelMessage),
) (sdk.ChannelHandle, error) {
	serverURL, _ := cfg["server_url"].(string)
	password, _ := cfg["password"].(string)
	chatGUID, _ := cfg["chat_guid"].(string)
	if serverURL == "" || password == "" || chatGUID == "" {
		return nil, fmt.Errorf("bluebubbles channel %q: server_url, password, and chat_guid are required", channelID)
	}
	serverURL = strings.TrimRight(serverURL, "/")

	allowedSenders := map[string]bool{}
	if v, ok := cfg["allowed_senders"].([]interface{}); ok {
		for _, s := range v {
			if e, ok := s.(string); ok && e != "" {
				allowedSenders[strings.ToLower(e)] = true
			}
		}
	}

	bot := &bbBot{
		channelID:      channelID,
		serverURL:      serverURL,
		password:       password,
		chatGUID:       chatGUID,
		allowPolling:   channels.PollingFallbackEnabled(cfg),
		allowedSenders: allowedSenders,
		onMessage:      onMessage,
		done:           make(chan struct{}),
		httpClient:     &http.Client{Timeout: 20 * time.Second},
	}

	runCtx, cancel := context.WithCancel(ctx)
	bot.cancel = cancel
	bot.stopped = make(chan struct{})
	go func() { defer close(bot.stopped); bot.run(runCtx) }()
	return bot, nil
}

// ─── Bot ──────────────────────────────────────────────────────────────────────

const (
	bbPollInterval = 5 * time.Second
	// bbBackfillLimit bounds the per-reconnect catch-up fetch.
	bbBackfillLimit = 100
)

type bbBot struct {
	stopped        chan struct{}
	closeOnce      sync.Once
	channelID      string
	serverURL      string
	password       string
	chatGUID       string
	allowPolling   bool
	allowedSenders map[string]bool
	onMessage      func(sdk.InboundChannelMessage)
	done           chan struct{}
	cancel         context.CancelFunc
	httpClient     *http.Client

	mu         sync.Mutex
	seenGUIDs  map[string]struct{}
	seeded     bool  // seenGUIDs holds the chat's recent history
	newestSeen int64 // newest dateCreated (epoch ms) seen: the backfill watermark
}

func (b *bbBot) ID() string { return b.channelID }

func (b *bbBot) Close() {
	b.closeOnce.Do(func() {
		if b.cancel != nil {
			b.cancel()
		}
		close(b.done)
		if b.stopped != nil {
			<-b.stopped
		}
	})
}

// run seeds dedup state, then supervises the event-driven Socket.IO push
// transport until ctx is cancelled. REST polling runs only when Socket.IO is
// unavailable and allow_polling is set.
func (b *bbBot) run(ctx context.Context) {
	b.mu.Lock()
	b.seenGUIDs = map[string]struct{}{}
	b.mu.Unlock()

	// Seed before either the Socket.IO or polling path so startup never
	// replays history.
	b.seed(ctx)

	var poll func(context.Context)
	if b.allowPolling {
		poll = b.pollLoop
	}
	channels.SuperviseReceiveStream(ctx, "bluebubbles: channel="+b.channelID, streamfallback.Dial(b.connectAndBackfill, poll), b.socketServe, nil)
}

// seed marks the latest 25 messages as seen without delivering them.
func (b *bbBot) seed(ctx context.Context) {
	msgs, err := b.fetchMessages(ctx, 25, 0)
	if err != nil {
		log.Printf("bluebubbles: history seed failed channel=%s: %v", b.channelID, err)
		return
	}
	b.mu.Lock()
	for _, m := range msgs {
		b.markSeenLocked(m)
	}
	b.seeded = true
	b.mu.Unlock()
}

// connectAndBackfill is the supervisor's dial step, so it runs on every
// (re)connect. After the handshake it fetches messages created since the newest
// one seen, recovering what arrived while the socket was down. Pushes received
// during the fetch wait on the socket until socketServe reads them, and GUID
// dedup drops the overlap. A failed backfill is logged rather than failing the
// dial, so a REST outage cannot hold a working socket down.
func (b *bbBot) connectAndBackfill(ctx context.Context) (*websocket.Conn, error) {
	conn, err := b.socketConnect(ctx)
	if err != nil {
		return nil, err
	}
	b.backfill(ctx)
	return conn, nil
}

func (b *bbBot) backfill(ctx context.Context) {
	b.mu.Lock()
	seeded, after := b.seeded, b.newestSeen
	b.mu.Unlock()
	if !seeded {
		// Without a seeded history, fetching would replay it; seed instead.
		b.seed(ctx)
		return
	}
	if after > 0 {
		// Overlap by 1ms so a message sharing the watermark's millisecond is
		// not skipped; dedup drops the repeat.
		after--
	}
	msgs, err := b.fetchMessages(ctx, bbBackfillLimit, after)
	if err != nil {
		log.Printf("bluebubbles: reconnect backfill failed channel=%s: %v", b.channelID, err)
		return
	}
	if len(msgs) == bbBackfillLimit {
		log.Printf("bluebubbles: reconnect backfill channel=%s hit the %d-message limit; older missed messages were not fetched", b.channelID, bbBackfillLimit)
	}
	// msgs is newest-first; deliver oldest first.
	for i := len(msgs) - 1; i >= 0; i-- {
		b.deliverMessage(msgs[i])
	}
}

// pollLoop is the REST polling fallback: a wait-and-check ticker over the
// BlueBubbles message endpoint. Prefer the Socket.IO push path; this exists
// only for servers where Socket.IO cannot be reached.
func (b *bbBot) pollLoop(ctx context.Context) {
	ticker := time.NewTicker(bbPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := b.poll(ctx); err != nil {
				sdk.ReportChannelTransportFailure(ctx, err)
				log.Printf("bluebubbles: poll error channel=%s: %v", b.channelID, err)
			} else {
				sdk.ReportChannelHealth(ctx, sdk.ChannelConnected)
			}
		}
	}
}

// bbMessage is a partial BlueBubbles message object.
type bbMessage struct {
	GUID        string    `json:"guid"`
	Text        string    `json:"text"`
	IsFromMe    bool      `json:"isFromMe"`
	Handle      *bbHandle `json:"handle"`
	DateCreated int64     `json:"dateCreated"`
}

type bbHandle struct {
	Address string `json:"address"`
}

type bbMessagesResp struct {
	Status int         `json:"status"`
	Data   []bbMessage `json:"data"`
}

// fetchMessages retrieves up to limit of the chat's newest messages via REST,
// newest first. A positive after (epoch ms) keeps only messages created after it.
func (b *bbBot) fetchMessages(ctx context.Context, limit int, after int64) ([]bbMessage, error) {
	u := fmt.Sprintf("%s/api/v1/chat/%s/message?password=%s&limit=%d&sort=desc",
		b.serverURL, url.PathEscape(b.chatGUID), url.QueryEscape(b.password), limit)
	if after > 0 {
		u += fmt.Sprintf("&after=%d", after)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, sdk.ErrChannelAuthentication
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var result bbMessagesResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return nil, err
	}
	return result.Data, nil
}

// poll fetches recent messages and delivers any unseen ones.
func (b *bbBot) poll(ctx context.Context) error {
	msgs, err := b.fetchMessages(ctx, 10, 0)
	if err != nil {
		return err
	}
	// msgs is newest-first; process in reverse to deliver oldest first.
	for i := len(msgs) - 1; i >= 0; i-- {
		b.deliverMessage(msgs[i])
	}
	return nil
}

// deliverMessage dedups by GUID, applies self/allowlist filtering, and delivers
// a message to the agent. It is shared by the Socket.IO push path and the
// polling fallback.
func (b *bbBot) deliverMessage(m bbMessage) {
	b.mu.Lock()
	fresh := b.markSeenLocked(m)
	b.mu.Unlock()
	if !fresh {
		return
	}

	// Skip messages sent by the bot itself.
	if m.IsFromMe {
		return
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		return
	}
	senderAddr := ""
	if m.Handle != nil {
		senderAddr = strings.ToLower(m.Handle.Address)
	}
	if len(b.allowedSenders) > 0 && !b.allowedSenders[senderAddr] {
		return
	}
	b.onMessage(sdk.InboundChannelMessage{
		ChannelID: b.channelID,
		SenderID:  senderAddr,
		Text:      text,
		EventID:   m.GUID,
		CreatedAt: m.DateCreated / 1000,
	})
}

// markSeenLocked records m for dedup and advances the backfill watermark. It
// reports whether m had not been seen before. b.mu must be held.
func (b *bbBot) markSeenLocked(m bbMessage) bool {
	if b.seenGUIDs == nil {
		b.seenGUIDs = map[string]struct{}{}
	}
	if m.DateCreated > b.newestSeen {
		b.newestSeen = m.DateCreated
	}
	if _, seen := b.seenGUIDs[m.GUID]; seen {
		return false
	}
	b.seenGUIDs[m.GUID] = struct{}{}
	return true
}

// ─── Socket.IO push (event-driven inbound) ────────────────────────────────

func (b *bbBot) socketURL() string {
	u := b.serverURL
	switch {
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + strings.TrimPrefix(u, "http://")
	}
	return u + "/socket.io/?EIO=4&transport=websocket&password=" + url.QueryEscape(b.password)
}

// socketConnect performs the Engine.IO v4 + Socket.IO handshake over WebSocket
// and returns a connection ready to receive events.
func (b *bbBot) socketConnect(ctx context.Context) (*websocket.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(dialCtx, b.socketURL(), nil)
	if err != nil {
		return nil, streamfallback.Handshake(resp, err)
	}
	conn.SetReadLimit(1 << 20)

	// Engine.IO OPEN packet: "0{...}".
	_, data, err := conn.Read(dialCtx)
	if err != nil {
		conn.Close(websocket.StatusInternalError, "handshake read")
		return nil, err
	}
	if len(data) == 0 || data[0] != '0' {
		conn.Close(websocket.StatusProtocolError, "bad handshake")
		return nil, fmt.Errorf("unexpected engine.io handshake: %q", string(data))
	}

	// Socket.IO CONNECT to the default namespace: "40".
	if err := conn.Write(dialCtx, websocket.MessageText, []byte("40")); err != nil {
		conn.Close(websocket.StatusInternalError, "connect write")
		return nil, err
	}

	// Await the Socket.IO CONNECT acknowledgement ("40..."), answering any
	// Engine.IO pings ("2") in the meantime.
	for {
		_, d, err := conn.Read(dialCtx)
		if err != nil {
			conn.Close(websocket.StatusInternalError, "connect ack")
			return nil, err
		}
		if len(d) == 0 {
			continue
		}
		switch {
		case d[0] == '2':
			_ = conn.Write(dialCtx, websocket.MessageText, []byte("3"))
		case len(d) >= 2 && d[0] == '4' && d[1] == '0':
			return conn, nil
		case len(d) >= 2 && d[0] == '4' && d[1] == '4':
			conn.Close(websocket.StatusPolicyViolation, "connect error")
			return nil, fmt.Errorf("socket.io connect error: %s", strings.TrimSpace(string(d[2:])))
		}
	}
}

// socketServe reads Engine.IO/Socket.IO frames and dispatches "new-message"
// events until the connection fails. It owns closing conn.
func (b *bbBot) socketServe(ctx context.Context, conn *websocket.Conn) error {
	defer conn.Close(websocket.StatusNormalClosure, "")
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			continue
		}
		switch data[0] {
		case '2': // Engine.IO PING → PONG
			if err := conn.Write(ctx, websocket.MessageText, []byte("3")); err != nil {
				return err
			}
		case '4': // Engine.IO MESSAGE → Socket.IO packet
			b.handleSocketPacket(data[1:])
		case '1': // Engine.IO CLOSE
			return fmt.Errorf("server closed engine.io connection")
		}
	}
}

// handleSocketPacket parses a Socket.IO packet and delivers "new-message"
// events. Only EVENT packets (type '2') in the default namespace are handled.
func (b *bbBot) handleSocketPacket(p []byte) {
	if len(p) == 0 || p[0] != '2' {
		return
	}
	idx := bytes.IndexByte(p, '[')
	if idx < 0 {
		return
	}
	var evt []json.RawMessage
	if err := json.Unmarshal(p[idx:], &evt); err != nil || len(evt) < 2 {
		return
	}
	var name string
	if err := json.Unmarshal(evt[0], &name); err != nil {
		return
	}
	if name != "new-message" {
		return
	}
	var m bbMessage
	if err := json.Unmarshal(evt[1], &m); err != nil {
		return
	}
	b.deliverMessage(m)
}

// Send posts a text message to the BlueBubbles chat via REST API.
func (b *bbBot) Send(ctx context.Context, text string) error {
	return b.sendText(ctx, b.chatGUID, text)
}

// SendTyping uses the bridge's private-API start-typing endpoint.
func (b *bbBot) SendTyping(ctx context.Context, _ int) error {
	endpoint := b.serverURL + "/api/v1/chat/" + url.PathEscape(b.chatGUID) + "/typing?password=" + url.QueryEscape(b.password)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("bluebubbles typing: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("bluebubbles typing: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (b *bbBot) sendText(ctx context.Context, chatGUID, text string) error {
	payload, _ := json.Marshal(map[string]any{
		"chatGuid": chatGUID,
		"message":  text,
		"method":   "apple-script",
		"tempGuid": fmt.Sprintf("temp-%d", time.Now().UnixNano()),
	})
	u := fmt.Sprintf("%s/api/v1/message/text?password=%s", b.serverURL, url.QueryEscape(b.password))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("bluebubbles send: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("bluebubbles send: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("bluebubbles send: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// SendMedia uploads staged local files through BlueBubbles' attachment API.
// Captions are sent as a separate text message because the attachment endpoint
// has no caption field.
func (b *bbBot) SendMedia(ctx context.Context, payload sdk.DirectTextMediaPayload) error {
	if err := channelmedia.Validate(payload.Media, channels.MediaLimits{}); err != nil {
		return fmt.Errorf("bluebubbles %s: %w", b.channelID, err)
	}
	chatGUID := strings.TrimSpace(payload.To)
	if chatGUID == "" {
		chatGUID = b.chatGUID
	}
	if strings.TrimSpace(payload.Text) != "" {
		if err := b.sendText(ctx, chatGUID, payload.Text); err != nil {
			return err
		}
	}
	for i, item := range payload.Media {
		if err := b.sendAttachment(ctx, chatGUID, item); err != nil {
			return fmt.Errorf("bluebubbles %s: media[%d]: %w", b.channelID, i, err)
		}
	}
	return nil
}

func (b *bbBot) sendAttachment(ctx context.Context, chatGUID string, item sdk.MediaPayloadInput) error {
	data, filename, _, err := channelmedia.ReadLocalFile(item, channels.DefaultMaxMediaBytes)
	if err != nil {
		return err
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("chatGuid", chatGUID); err != nil {
		return err
	}
	if err := writer.WriteField("method", "apple-script"); err != nil {
		return err
	}
	if err := writer.WriteField("tempGuid", fmt.Sprintf("temp-%d", time.Now().UnixNano())); err != nil {
		return err
	}
	part, err := writer.CreateFormFile("attachment", filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	u := fmt.Sprintf("%s/api/v1/message/attachment?password=%s&chatGuid=%s", b.serverURL, url.QueryEscape(b.password), url.QueryEscape(chatGUID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &body)
	if err != nil {
		return fmt.Errorf("upload attachment: build request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("upload attachment: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// AddReaction sends a Tapback reaction to a specific message.
// emoji should be one of: love, like, dislike, laugh, emphasize, question.
func (b *bbBot) AddReaction(ctx context.Context, msgGUID, emoji string) error {
	payload, _ := json.Marshal(map[string]any{
		"chatGuid":            b.chatGUID,
		"selectedMessageGuid": msgGUID,
		"reaction":            emoji,
	})
	u := fmt.Sprintf("%s/api/v1/message/react?password=%s", b.serverURL, url.QueryEscape(b.password))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("bluebubbles react: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("bluebubbles react: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("bluebubbles react: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// RemoveReaction removes a Tapback reaction. BlueBubbles does not expose a
// dedicated remove endpoint; sending the same reaction type again acts as a toggle.
func (b *bbBot) RemoveReaction(ctx context.Context, msgGUID, emoji string) error {
	return b.AddReaction(ctx, msgGUID, emoji)
}

// Ensure bbBot satisfies the optional channel handle contracts.
var _ sdk.ReactionHandle = (*bbBot)(nil)
var _ sdk.MediaHandle = (*bbBot)(nil)
