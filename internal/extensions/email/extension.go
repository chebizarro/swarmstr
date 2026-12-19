// Package email implements an Email channel extension for metiq using IMAP
// IDLE (receive inbound) and SMTP (send outbound).
//
// Registration: import _ "metiq/internal/extensions/email" in the daemon
// main.go to include this plugin in the binary.
//
// Config schema (under nostr_channels.<name>.config):
//
//	{
//	  "imap_host": "imap.gmail.com:993",     // required: IMAP server
//	  "imap_user": "you@gmail.com",          // required
//	  "imap_pass": "app-password",           // required
//	  "smtp_host": "smtp.gmail.com:587",     // required: SMTP server
//	  "smtp_user": "you@gmail.com",          // optional: defaults to imap_user
//	  "smtp_pass": "app-password",           // optional: defaults to imap_pass
//	  "from_addr": "you@gmail.com",          // From: header for outbound
//	  "mailbox": "INBOX",                    // optional: default INBOX
//	  "allow_polling": false,                 // explicit opt-in when IMAP IDLE is unavailable
//	  "poll_interval_s": 30,                  // optional: default 30s when polling is allowed
//	  "allowed_senders": ["boss@corp.com"]   // optional: allow-list
//	}
package email

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"

	"metiq/internal/extensions/channelmedia"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func init() {
	sdk.RegisterChannelConstructor("email", func() sdk.ChannelPlugin { return &EmailPlugin{} })
}

// EmailPlugin is the factory for Email channel instances.
type EmailPlugin struct {
	imapDial func(context.Context, string) (net.Conn, error)
}

func (e *EmailPlugin) ID() string   { return "email" }
func (e *EmailPlugin) Type() string { return "Email (IMAP+SMTP)" }

func (e *EmailPlugin) ConfigSchema() map[string]any {
	return map[string]any{
		"imap_host":       "imap.example.com:993",
		"imap_user":       "user@example.com",
		"imap_pass":       "",
		"smtp_host":       "smtp.example.com:587",
		"smtp_user":       "",
		"smtp_pass":       "",
		"from_addr":       "user@example.com",
		"mailbox":         "INBOX",
		"allow_polling":   false,
		"poll_interval_s": 30,
		"allowed_senders": []string{},
	}
}

// Capabilities declares the features supported by the Email channel.
func (e *EmailPlugin) Capabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		Typing:          false,
		Reactions:       false,
		Threads:         true, // email supports threading via In-Reply-To header
		Audio:           false,
		Edit:            false,
		MultiAccount:    true,
		Media:           true,
		DirectTextMedia: true,
	}
}

func (e *EmailPlugin) GatewayMethods() []sdk.GatewayMethod {
	return nil
}

func (e *EmailPlugin) Connect(
	ctx context.Context,
	channelID string,
	cfg map[string]any,
	onMessage func(sdk.InboundChannelMessage),
) (sdk.ChannelHandle, error) {
	imapHost := stringCfg(cfg, "imap_host", "")
	imapUser := stringCfg(cfg, "imap_user", "")
	imapPass := stringCfg(cfg, "imap_pass", "")
	smtpHost := stringCfg(cfg, "smtp_host", "")
	smtpUser := stringCfg(cfg, "smtp_user", imapUser)
	smtpPass := stringCfg(cfg, "smtp_pass", imapPass)
	fromAddr := stringCfg(cfg, "from_addr", imapUser)
	mailbox := stringCfg(cfg, "mailbox", "INBOX")
	if mailbox == "" {
		mailbox = "INBOX"
	}
	allowPolling := channels.PollingFallbackEnabled(cfg)
	pollSeconds := intCfg(cfg, "poll_interval_s", 30)
	if pollSeconds < 5 {
		pollSeconds = 5
	}

	if imapHost == "" || imapUser == "" || imapPass == "" {
		return nil, fmt.Errorf("email plugin %s: imap_host, imap_user, imap_pass are required", channelID)
	}
	if smtpHost == "" {
		return nil, fmt.Errorf("email plugin %s: smtp_host is required", channelID)
	}

	var allowedSenders map[string]bool
	if senders, ok := cfg["allowed_senders"].([]any); ok && len(senders) > 0 {
		allowedSenders = map[string]bool{}
		for _, s := range senders {
			if addr, ok := s.(string); ok && addr != "" {
				allowedSenders[strings.ToLower(strings.TrimSpace(addr))] = true
			}
		}
	}

	b := &emailBot{
		imapDial: e.imapDial, stopped: make(chan struct{}), seenMessages: channels.NewSeenCache(),
		channelID:      channelID,
		imapHost:       imapHost,
		imapUser:       imapUser,
		imapPass:       imapPass,
		smtpHost:       smtpHost,
		smtpUser:       smtpUser,
		smtpPass:       smtpPass,
		fromAddr:       fromAddr,
		mailbox:        mailbox,
		allowPolling:   allowPolling,
		pollInterval:   time.Duration(pollSeconds) * time.Second,
		allowedSenders: allowedSenders,
		onMessage:      onMessage,
		seenUIDs:       map[string]bool{},
	}

	// Prefer event-driven IMAP IDLE. Periodic IMAP SEARCH is used only when the
	// server lacks IDLE and allow_polling is explicitly enabled.
	runCtx, cancel := context.WithCancel(ctx)
	b.cancel = cancel
	go func() { defer close(b.stopped); b.run(runCtx) }()
	return b, nil
}

// ─── emailBot ──────────────────────────────────────────────────────────────────

type emailBot struct {
	imapDial       func(context.Context, string) (net.Conn, error)
	stopped        chan struct{}
	seenMessages   *channels.SeenCache
	channelID      string
	imapHost       string
	imapUser       string
	imapPass       string
	smtpHost       string
	smtpUser       string
	smtpPass       string
	fromAddr       string
	mailbox        string
	allowPolling   bool
	pollInterval   time.Duration
	allowedSenders map[string]bool
	onMessage      func(sdk.InboundChannelMessage)

	mu       sync.Mutex
	seenUIDs map[string]bool
	closed   bool
	cancel   context.CancelFunc
	// lastReplyTo tracks the most recent sender's address for outbound reply.
	lastReplyTo  string
	lastThreadID string
}

func (b *emailBot) ID() string { return b.channelID }

// Send replies to the last seen sender using SMTP.
func (b *emailBot) Send(ctx context.Context, text string) error {
	b.mu.Lock()
	to := replyTargetFromContextOrLast(ctx, b.lastReplyTo)
	b.mu.Unlock()
	if to == "" {
		return fmt.Errorf("no recipient known yet for email channel %s", b.channelID)
	}
	return sendEmail(b.smtpHost, b.smtpUser, b.smtpPass, b.fromAddr, to,
		"Re: metiq reply", text)
}

// SendMedia sends staged local attachments. MIME is sniffed from the
// actual bytes; attachment URLs never trigger an SMTP adapter download.
func (b *emailBot) SendMedia(ctx context.Context, payload sdk.DirectTextMediaPayload) error {
	if err := channelmedia.Validate(payload.Media, channels.MediaLimits{}); err != nil {
		return err
	}
	to := strings.TrimSpace(payload.To)
	if to == "" {
		b.mu.Lock()
		to = replyTargetFromContextOrLast(ctx, b.lastReplyTo)
		b.mu.Unlock()
	}
	recipient, err := mail.ParseAddress(to)
	if err != nil {
		return fmt.Errorf("email: invalid media recipient: %w", err)
	}
	from, err := mail.ParseAddress(b.fromAddr)
	if err != nil {
		return fmt.Errorf("email: invalid sender: %w", err)
	}
	var parts bytes.Buffer
	writer := multipart.NewWriter(&parts)
	add := func(headers textproto.MIMEHeader, data []byte) error {
		headers.Set("Content-Transfer-Encoding", "base64")
		part, err := writer.CreatePart(headers)
		if err != nil {
			return err
		}
		enc := base64.StdEncoding.EncodeToString(data)
		for len(enc) > 0 {
			n := min(76, len(enc))
			if _, err := io.WriteString(part, enc[:n]+"\r\n"); err != nil {
				return err
			}
			enc = enc[n:]
		}
		return nil
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	if err := add(h, []byte(payload.Text)); err != nil {
		return err
	}
	remaining := int64(channels.DefaultMaxMediaBytes)
	for _, item := range payload.Media {
		if remaining <= 0 {
			return fmt.Errorf("email: attachments exceed aggregate byte limit")
		}
		data, name, _, err := channelmedia.ReadLocalFile(item, remaining)
		if err != nil {
			return err
		}
		remaining -= int64(len(data))
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", http.DetectContentType(data))
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		if err := add(h, data); err != nil {
			return err
		}
	}
	if err := writer.Close(); err != nil {
		return err
	}
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\nTo: %s\r\nSubject: Re: metiq reply\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=%q\r\n\r\n", from.String(), recipient.String(), writer.Boundary())
	msg.Write(parts.Bytes())
	host, _, err := net.SplitHostPort(b.smtpHost)
	if err != nil {
		host = b.smtpHost
	}
	return smtp.SendMail(b.smtpHost, smtp.PlainAuth("", b.smtpUser, b.smtpPass, host), from.Address, []string{recipient.Address}, msg.Bytes())
}

// SendTo sends an email to an explicit recipient address.
func (b *emailBot) SendTo(ctx context.Context, to, subject, text string) error {
	return sendEmail(b.smtpHost, b.smtpUser, b.smtpPass, b.fromAddr, to, subject, text)
}

func (b *emailBot) Close() {
	b.mu.Lock()
	b.closed = true
	cancel := b.cancel
	b.mu.Unlock()
	if cancel != nil {
		cancel()
		<-b.stopped
	}
	log.Printf("email channel %s closed", b.channelID)
}

func (b *emailBot) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// ─── ThreadHandle ────────────────────────────────────────────────────────────

// SendInThread replies to a specific email thread identified by threadID.
// threadID is used as the In-Reply-To and References header value.
func (b *emailBot) SendInThread(ctx context.Context, threadID, text string) error {
	b.mu.Lock()
	to := replyTargetFromContextOrLast(ctx, b.lastReplyTo)
	b.mu.Unlock()
	if to == "" {
		return fmt.Errorf("email channel %s: no recipient known for thread reply", b.channelID)
	}
	// Build a reply with In-Reply-To header referencing threadID.
	return sendEmailInThread(b.smtpHost, b.smtpUser, b.smtpPass, b.fromAddr, to,
		"Re: "+threadID, threadID, text)
}

// poll periodically checks the IMAP mailbox for new messages.
func (b *emailBot) poll(ctx context.Context) {
	ticker := time.NewTicker(b.pollInterval)
	defer ticker.Stop()
	// First check immediately.
	b.checkMail(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			c := b.closed
			b.mu.Unlock()
			if c {
				return
			}
			b.checkMail(ctx)
		}
	}
}

// checkMail fetches unseen messages from the IMAP server using the IMAP4
// plain-text protocol (RFC 3501).  We implement a minimal subset over TLS:
// LOGIN → SELECT → SEARCH UNSEEN → FETCH headers+body → LOGOUT.
//
// Note: this is a lightweight implementation that works with standard IMAP
// servers (Gmail, Outlook, Fastmail).  For production use, consider a full
// IMAP library.
func (b *emailBot) checkMail(ctx context.Context) {
	msgs, err := imapFetchUnseen(ctx, b.imapHost, b.imapUser, b.imapPass, b.mailbox)
	if err != nil {
		log.Printf("email channel %s: IMAP error: %v", b.channelID, err)
		return
	}
	b.deliver(msgs)
}

// deliver applies allowlist filtering, dedups by UID, and delivers messages to
// the agent. It is shared by the IMAP IDLE path and the polling fallback.
func (b *emailBot) deliver(msgs []imapMessage) {
	for _, m := range msgs {
		from := strings.TrimSpace(m.from)
		if addr, err := mail.ParseAddress(from); err == nil {
			from = addr.Address
		}
		if len(b.allowedSenders) > 0 && !b.allowedSenders[strings.ToLower(from)] {
			continue
		}
		id := firstNonEmpty(m.messageID, m.uid)
		if b.seenMessages != nil {
			if id != "" && b.seenMessages.Add(id) {
				continue
			}
		} else {
			b.mu.Lock()
			if b.seenUIDs == nil {
				b.seenUIDs = map[string]bool{}
			}
			if b.seenUIDs[id] {
				b.mu.Unlock()
				continue
			}
			b.seenUIDs[id] = true
			b.mu.Unlock()
		}
		threadID := emailThreadID(m)
		b.mu.Lock()
		b.lastReplyTo = from
		b.lastThreadID = threadID
		b.mu.Unlock()

		log.Printf("email channel %s: message from=%s subject=%q", b.channelID, from, m.subject)
		b.onMessage(sdk.InboundChannelMessage{
			ChannelID:      b.channelID,
			SenderID:       from,
			Text:           strings.TrimSpace(m.subject + "\n" + m.body),
			EventID:        id,
			CreatedAt:      m.date.Unix(),
			ThreadID:       threadID,
			ReplyToEventID: strings.TrimSpace(m.inReplyTo),
		})
	}
}

// ─── Event-driven inbound (IMAP IDLE) ────────────────────────────────────

// run prefers event-driven IMAP IDLE (RFC 2177). If the server does not
// advertise IDLE, SEARCH polling runs only with explicit allow_polling opt-in.
func (b *emailBot) run(ctx context.Context) {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil || b.isClosed() {
			return
		}
		unsupported, err := b.idleCycle(ctx)
		if unsupported {
			if !b.allowPolling {
				log.Printf("email channel %s: server does not advertise IMAP IDLE; polling fallback disabled (set allow_polling=true to opt in)", b.channelID)
				return
			}
			log.Printf("email channel %s: server does not advertise IMAP IDLE; using explicitly enabled IMAP SEARCH polling fallback (host=%s user=%s poll=%s)", b.channelID, b.imapHost, b.imapUser, b.pollInterval)
			b.poll(ctx)
			return
		}
		if ctx.Err() != nil || b.isClosed() {
			return
		}
		if err != nil {
			log.Printf("email channel %s: IMAP IDLE session ended (%v); reconnecting in %s", b.channelID, err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff = min(backoff*2, 60*time.Second)
		}
	}
}

// idleCycle connects, verifies IDLE support, and watches the mailbox using IMAP
// IDLE until the session ends. It returns unsupported=true (with a nil error) if
// the server does not advertise IDLE, allowing the caller to reject delivery or
// enter the explicitly enabled polling fallback.
func (b *emailBot) idleCycle(ctx context.Context) (unsupported bool, err error) {
	dial := b.imapDial
	if dial == nil {
		dial = imapDialContext
	}
	ic, err := imapDialLogin(ctx, dial, b.imapHost, b.imapUser, b.imapPass)
	if err != nil {
		return false, err
	}
	defer ic.close()

	caps, cerr := ic.capability()
	if cerr != nil {
		return false, cerr
	}
	if !hasCapability(caps, "IDLE") {
		return true, nil
	}
	if err := ic.selectMailbox(b.mailbox); err != nil {
		return false, err
	}
	log.Printf("email channel %s connected via IMAP IDLE push (host=%s user=%s mailbox=%s)", b.channelID, b.imapHost, b.imapUser, b.mailbox)

	// Deliver any unseen messages already waiting before we start idling.
	if msgs, ferr := ic.fetchUnseen(); ferr == nil {
		b.deliver(msgs)
	}

	for {
		if ctx.Err() != nil || b.isClosed() {
			return false, ctx.Err()
		}
		changed, ierr := ic.idleOnce(ctx, 29*time.Minute)
		if ierr != nil {
			return false, ierr
		}
		if b.isClosed() {
			return false, nil
		}
		if changed {
			msgs, ferr := ic.fetchUnseen()
			if ferr != nil {
				return false, ferr
			}
			b.deliver(msgs)
		}
	}
}

// ─── Minimal IMAP client ──────────────────────────────────────────────────────

type imapMessage struct {
	uid        string
	from       string
	subject    string
	body       string
	date       time.Time
	messageID  string
	inReplyTo  string
	references string
}

// imapFetchUnseen connects to the IMAP server over TLS and fetches unseen
// messages from mailbox.  Returns a slice of messages (possibly empty).
func imapFetchUnseen(ctx context.Context, host, user, pass, mailbox string) ([]imapMessage, error) {
	ic, err := imapDialLogin(ctx, imapDialContext, host, user, pass)
	if err != nil {
		return nil, err
	}
	defer ic.close()
	if err := ic.selectMailbox(mailbox); err != nil {
		return nil, err
	}
	return ic.fetchUnseen()
}

// imapDialContext establishes a TLS connection to an IMAP server. It is a
// package variable so tests can substitute a fake (plaintext) server.
var imapDialContext = func(ctx context.Context, host string) (net.Conn, error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 15 * time.Second},
		Config:    &tls.Config{InsecureSkipVerify: false},
	}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// imapConn is a minimal IMAP connection over a net.Conn.
type imapConn struct {
	conn   io.ReadWriter
	raw    net.Conn
	reader *bufio.Reader
	tag    int
}

// imapDialLogin opens a connection, reads the greeting, and logs in. The
// returned connection is persistent (suitable for IDLE).
func imapDialLogin(ctx context.Context, dial func(context.Context, string) (net.Conn, error), host, user, pass string) (*imapConn, error) {
	conn, err := dial(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("IMAP connect %s: %w", host, err)
	}
	ic := &imapConn{conn: conn, raw: conn, reader: bufio.NewReader(conn), tag: 1}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := ic.readLine(); err != nil {
		ic.close()
		return nil, fmt.Errorf("IMAP greeting: %w", err)
	}
	if _, err := ic.cmd(fmt.Sprintf("LOGIN %q %q", user, pass)); err != nil {
		ic.close()
		return nil, fmt.Errorf("IMAP LOGIN: %w", err)
	}
	return ic, nil
}

// close sends LOGOUT (best effort) and closes the underlying connection.
func (c *imapConn) close() {
	if c.raw != nil {
		_ = c.raw.SetDeadline(time.Now().Add(5 * time.Second))
	}
	_, _ = c.cmd("LOGOUT")
	if c.raw != nil {
		_ = c.raw.Close()
	}
}

// capability returns the server capability tokens.
func (c *imapConn) capability() ([]string, error) {
	lines, err := c.cmd("CAPABILITY")
	if err != nil {
		return nil, err
	}
	var caps []string
	for _, l := range lines {
		if strings.HasPrefix(l, "* CAPABILITY") {
			caps = append(caps, strings.Fields(strings.TrimPrefix(l, "* CAPABILITY"))...)
		}
	}
	return caps, nil
}

func (c *imapConn) selectMailbox(mailbox string) error {
	_, err := c.cmd(fmt.Sprintf("SELECT %q", mailbox))
	return err
}

// fetchUnseen runs SEARCH UNSEEN + FETCH on a persistent connection.
func (c *imapConn) fetchUnseen() ([]imapMessage, error) {
	resp, err := c.cmd("UID SEARCH UNSEEN")
	if err != nil {
		return nil, err
	}
	var msgs []imapMessage
	for _, uid := range parseSearchResult(resp) {
		if _, err := strconv.ParseUint(uid, 10, 32); err != nil {
			return nil, fmt.Errorf("IMAP: invalid UID %q", uid)
		}
		msg, err := c.fetchMessage(uid)
		if err != nil {
			return nil, err
		}
		if msg != nil {
			msgs = append(msgs, *msg)
		}
	}
	return msgs, nil
}

// fetchMessage consumes the IMAP literal before reading the protocol trailer.
// Envelope normalization must not include FETCH framing in the email body.
func (c *imapConn) fetchMessage(uid string) (*imapMessage, error) {
	tag := fmt.Sprintf("T%04d", c.tag)
	c.tag++
	if c.raw != nil {
		_ = c.raw.SetDeadline(time.Now().Add(15 * time.Second))
	}
	if _, err := fmt.Fprintf(c.conn, "%s UID FETCH %s (BODY.PEEK[])\r\n", tag, uid); err != nil {
		return nil, err
	}
	var msg *imapMessage
	for {
		line, err := c.readLine()
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(line, tag+" OK") {
			return msg, nil
		}
		if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
			return nil, fmt.Errorf("IMAP FETCH: %s", line)
		}
		if !strings.HasPrefix(line, "* ") || !strings.Contains(strings.ToUpper(line), " FETCH ") || !strings.HasSuffix(line, "}") {
			continue
		}
		open := strings.LastIndexByte(line, '{')
		if open < 0 {
			return nil, fmt.Errorf("IMAP FETCH: malformed literal")
		}
		size, err := strconv.Atoi(line[open+1 : len(line)-1])
		if err != nil || size < 0 || size > 4<<20 {
			return nil, fmt.Errorf("IMAP FETCH: invalid literal size")
		}
		raw := make([]byte, size)
		if _, err := io.ReadFull(c.reader, raw); err != nil {
			return nil, err
		}
		parsed := parseSimpleMessage(uid, strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"))
		msg = &parsed
	}
}

// idleOnce issues an IMAP IDLE command (RFC 2177) and waits up to refresh for a
// mailbox change (untagged EXISTS/RECENT) or context cancellation. It always
// ends the IDLE with DONE before returning. changed reports whether new mail was
// signalled; a nil error with changed=false means the refresh interval elapsed
// and the caller should IDLE again.
func (c *imapConn) idleOnce(ctx context.Context, refresh time.Duration) (changed bool, err error) {
	tag := fmt.Sprintf("T%04d", c.tag)
	c.tag++
	if c.raw != nil {
		_ = c.raw.SetDeadline(time.Now().Add(15 * time.Second))
	}
	if _, err := io.WriteString(c.conn, tag+" IDLE\r\n"); err != nil {
		return false, err
	}

	// Install cancellation after the refresh deadline so an already canceled
	// context cannot have its wakeup overwritten by that deadline.
	if c.raw != nil {
		_ = c.raw.SetReadDeadline(time.Now().Add(refresh))
	}
	wakeDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		if c.raw != nil {
			_ = c.raw.SetReadDeadline(time.Now())
		}
		close(wakeDone)
	})
	finish := sync.OnceFunc(func() {
		if !stop() {
			<-wakeDone
		}
	})
	defer finish()

	for {
		line, rerr := c.readLine()
		if rerr != nil {
			// Timeout (refresh), context cancel, or connection error. End IDLE.
			finish()
			if c.raw != nil {
				_ = c.raw.SetDeadline(time.Now().Add(5 * time.Second))
			}
			_, _ = io.WriteString(c.conn, "DONE\r\n")
			_ = c.drainUntilTag(tag)
			if c.raw != nil {
				_ = c.raw.SetReadDeadline(time.Time{})
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
				return false, nil
			}
			return false, rerr
		}
		if strings.HasPrefix(line, "+") {
			// "+ idling" continuation.
			continue
		}
		up := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(line, "* ") && (strings.HasSuffix(up, " EXISTS") || strings.HasSuffix(up, " RECENT")) {
			finish()
			if c.raw != nil {
				_ = c.raw.SetDeadline(time.Now().Add(5 * time.Second))
			}
			_, _ = io.WriteString(c.conn, "DONE\r\n")
			derr := c.drainUntilTag(tag)
			if c.raw != nil {
				_ = c.raw.SetReadDeadline(time.Time{})
			}
			return true, derr
		}
		// Ignore other untagged responses during IDLE.
	}
}

// drainUntilTag reads lines until the tagged completion for tag.
func (c *imapConn) drainUntilTag(tag string) error {
	for {
		line, err := c.readLine()
		if err != nil {
			return err
		}
		if strings.HasPrefix(line, tag+" OK") {
			return nil
		}
		if strings.HasPrefix(line, tag+" NO") || strings.HasPrefix(line, tag+" BAD") {
			return fmt.Errorf("IMAP IDLE: %s", line)
		}
	}
}

func hasCapability(caps []string, want string) bool {
	for _, c := range caps {
		if strings.EqualFold(c, want) {
			return true
		}
	}
	return false
}

func (c *imapConn) readLine() (string, error) {
	if c.reader == nil {
		c.reader = bufio.NewReader(c.conn)
	}
	line, err := c.reader.ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}

func (c *imapConn) cmd(command string) ([]string, error) {
	if c.raw != nil {
		_ = c.raw.SetDeadline(time.Now().Add(15 * time.Second))
	}
	tag := fmt.Sprintf("T%04d", c.tag)
	c.tag++
	line := tag + " " + command + "\r\n"
	if _, err := io.WriteString(c.conn, line); err != nil {
		return nil, err
	}
	var lines []string
	for {
		l, err := c.readLine()
		if err != nil {
			return lines, err
		}
		lines = append(lines, l)
		if strings.HasPrefix(l, tag+" OK") || strings.HasPrefix(l, tag+" NO") || strings.HasPrefix(l, tag+" BAD") {
			if strings.HasPrefix(l, tag+" NO") || strings.HasPrefix(l, tag+" BAD") {
				return lines, fmt.Errorf("IMAP error: %s", l)
			}
			return lines, nil
		}
	}
}

func parseSearchResult(lines []string) []string {
	for _, l := range lines {
		if strings.HasPrefix(l, "* SEARCH ") {
			parts := strings.Fields(strings.TrimPrefix(l, "* SEARCH "))
			return parts
		}
	}
	return nil
}

func emailThreadID(m imapMessage) string {
	if strings.TrimSpace(m.inReplyTo) != "" {
		return strings.TrimSpace(m.inReplyTo)
	}
	refs := strings.Fields(m.references)
	if len(refs) > 0 {
		return refs[0]
	}
	return strings.TrimSpace(m.messageID)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseSimpleMessage(uid string, lines []string) imapMessage {
	msg := imapMessage{uid: uid, date: time.Now()}
	body := strings.Join(lines, "\n")
	// Extract From:, Subject: headers from raw response.
	for _, line := range lines {
		if line == "" {
			break
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "from: ") {
			msg.from = strings.TrimSpace(line[6:])
		} else if strings.HasPrefix(lower, "subject: ") {
			msg.subject = strings.TrimSpace(line[9:])
		} else if strings.HasPrefix(lower, "date: ") {
			if ts, err := mail.ParseDate(strings.TrimSpace(line[6:])); err == nil {
				msg.date = ts
			}
		} else if strings.HasPrefix(lower, "message-id: ") {
			msg.messageID = strings.TrimSpace(line[len("message-id: "):])
		} else if strings.HasPrefix(lower, "in-reply-to: ") {
			msg.inReplyTo = strings.TrimSpace(line[len("in-reply-to: "):])
		} else if strings.HasPrefix(lower, "references: ") {
			msg.references = strings.TrimSpace(line[len("references: "):])
		}
	}
	// Body: everything after the first blank line.
	idx := strings.Index(body, "\r\n\r\n")
	if idx < 0 {
		idx = strings.Index(body, "\n\n")
	}
	if idx >= 0 {
		msg.body = strings.TrimSpace(body[idx:])
	}
	return msg
}

// ─── SMTP send ────────────────────────────────────────────────────────────────

func sendEmailInThread(smtpHost, user, pass, from, to, subject, inReplyTo, body string) error {
	host, _, err := net.SplitHostPort(smtpHost)
	if err != nil {
		host = smtpHost
	}
	auth := smtp.PlainAuth("", user, pass, host)
	msg := buildEmailMessageInThread(from, to, subject, inReplyTo, body)
	return smtp.SendMail(smtpHost, auth, from, []string{to}, msg)
}

func buildEmailMessageInThread(from, to, subject, inReplyTo, body string) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", to)
	fmt.Fprintf(&buf, "Subject: %s\r\n", subject)
	if inReplyTo != "" {
		fmt.Fprintf(&buf, "In-Reply-To: %s\r\n", inReplyTo)
		fmt.Fprintf(&buf, "References: %s\r\n", inReplyTo)
	}
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: text/plain; charset=utf-8\r\n")
	fmt.Fprintf(&buf, "Content-Transfer-Encoding: base64\r\n")
	fmt.Fprintf(&buf, "\r\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		fmt.Fprintf(&buf, "%s\r\n", encoded[i:end])
	}
	return buf.Bytes()
}

func sendEmail(smtpHost, user, pass, from, to, subject, body string) error {
	host, _, err := net.SplitHostPort(smtpHost)
	if err != nil {
		host = smtpHost
	}

	auth := smtp.PlainAuth("", user, pass, host)
	msg := buildEmailMessage(from, to, subject, body)
	return smtp.SendMail(smtpHost, auth, from, []string{to}, msg)
}

func buildEmailMessage(from, to, subject, body string) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", to)
	fmt.Fprintf(&buf, "Subject: %s\r\n", subject)
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: text/plain; charset=utf-8\r\n")
	fmt.Fprintf(&buf, "Content-Transfer-Encoding: base64\r\n")
	fmt.Fprintf(&buf, "\r\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	// Split into 76-char lines per RFC 2045.
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		fmt.Fprintf(&buf, "%s\r\n", encoded[i:end])
	}
	return buf.Bytes()
}

func replyTargetFromContextOrLast(ctx context.Context, fallback string) string {
	target := strings.TrimSpace(sdk.ChannelReplyTarget(ctx))
	if target != "" {
		return target
	}
	return strings.TrimSpace(fallback)
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func stringCfg(cfg map[string]any, key, def string) string {
	if v, ok := cfg[key].(string); ok && v != "" {
		return v
	}
	return def
}

func intCfg(cfg map[string]any, key string, def int) int {
	if v, ok := cfg[key].(float64); ok {
		return int(v)
	}
	if v, ok := cfg[key].(int); ok {
		return v
	}
	return def
}
