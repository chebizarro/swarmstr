// Package conformtest runs the shared channel adapter contract against fakes.
package conformtest

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"metiq/internal/plugins/sdk"
)

const ChannelID = "conformance"
const Text = "outbound fixture"
const Edit = "edited fixture"
const Emoji = "👍"
const MediaURL = "https://media.example.test/fixture.png"
const MediaBytes = "fixture-media"
const AudioBytes = "ID3fixture-audio"
const VoiceBytes = "OggS\x00fixture-audio"

type Request struct {
	Method, Path, BodyContains, Response string
	Check                                func(*http.Request, []byte)
}

type Fixture struct {
	// Reaction is the platform-specific reaction value. Blank means Unicode 👍.
	Reaction string
	// Advertised operations require matching wire expectations.
	Thread, Typing, Reply, Media, Audio []Request
	AttachmentRequests                  []Request
	RemoteMedia                         bool
	ImageMedia                          bool
	Plugin                              sdk.ChannelPluginWithCapabilities
	Config                              map[string]any
	Capabilities                        sdk.ChannelCapabilities
	// Install routes outbound requests to the fake before Connect or via the
	// returned binder (only for adapters that don't use HTTP during Connect).
	Install func(*http.Client) func(sdk.ChannelHandle)
	// AsyncSetup waits for the final startup response body to be closed.
	AsyncSetup bool
	// FollowUp drives workflows that require a later webhook, with ordered wire expectations per step.
	FollowUp func(context.Context, sdk.ChannelHandle, func([]Request, func()))
	Webhook  func(string, http.ResponseWriter, *http.Request)
	// A replay has the same message ID, not necessarily the same envelope ID.
	Inbound                                                      func(replay bool) *http.Request
	Want                                                         sdk.InboundChannelMessage
	Setup, InboundRequests, Teardown, Send, Edit, React, Unreact []Request
}

// StreamFixture supplies the protocol side of the same contract as Fixture.
// Deliver releases an initial message and, when a Barrier is set, an ordered
// replay followed by a distinct message. The distinct message is the receipt
// that proves the adapter processed the replay, without a negative time wait.
// Use NoMessageID only for protocols without a stable inbound identifier.
type StreamFixture struct {
	VoiceNote    bool
	RemoteMedia  bool
	ImageMedia   bool
	Plugin       sdk.ChannelPluginWithCapabilities
	Config       map[string]any
	Capabilities sdk.ChannelCapabilities
	Want         sdk.InboundChannelMessage
	Barrier      *sdk.InboundChannelMessage
	NoMessageID  string
	Reaction     string
	Deliver      func(context.Context)
	// Exercise scripts success and rejection on the wire, invoking call once
	// per script. For write-only protocols rejection can be a failed write.
	Exercise func(*testing.T, string, func() error)
	// Closed verifies connection/worker shutdown after Close returns.
	Closed func(context.Context)
}

func RunStream(t *testing.T, f StreamFixture) {
	t.Helper()
	if f.Deliver == nil || f.Closed == nil || f.Exercise == nil {
		t.Fatal("incomplete transport fixture")
	}
	if f.Want.EventID != "" {
		if f.Barrier == nil || f.Barrier.EventID == "" || f.Barrier.EventID == f.Want.EventID {
			t.Fatal("message ID requires a distinct replay barrier")
		}
	} else if f.NoMessageID == "" || f.Barrier != nil {
		t.Fatal("missing protocol reason for absence of message ID")
	}
	run(t, contract{
		plugin: f.Plugin, cfg: f.Config, caps: f.Capabilities, want: f.Want, reaction: f.Reaction,
		barrier: f.Barrier, asynchronous: true, remoteMedia: f.RemoteMedia, imageMedia: f.ImageMedia,
		voiceNote: f.VoiceNote, deliver: f.Deliver, exercise: f.Exercise, afterClose: f.Closed,
	})
}

type contract struct {
	voiceNote                             bool
	checkAttachments                      func(func())
	followUp                              func(context.Context, sdk.ChannelHandle)
	plugin                                sdk.ChannelPluginWithCapabilities
	cfg                                   map[string]any
	caps                                  sdk.ChannelCapabilities
	want                                  sdk.InboundChannelMessage
	reaction                              string
	barrier                               *sdk.InboundChannelMessage
	asynchronous, remoteMedia, imageMedia bool
	setup                                 func(context.Context, sdk.ChannelHandle)
	deliver                               func(context.Context)
	replay                                func()
	exercise                              func(*testing.T, string, func() error)
	beforeClose                           func()
	afterClose                            func(context.Context)
}

// run owns the contract; the transport only drives frames/requests and
// supplies observable receipts. No driver substitutes an adapter callback.
func run(t *testing.T, c contract) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Don't let the watchdog close the adapter on its behalf.
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	var mu sync.Mutex
	var got []sdk.InboundChannelMessage
	changed := make(chan struct{}, 1)
	h := connect(t, runCtx, c.plugin, c.cfg, c.caps, func(m sdk.InboundChannelMessage) {
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	closeHandle := sync.OnceFunc(func() {
		if c.beforeClose != nil {
			c.beforeClose()
		}
		h.Close()
	})
	defer closeHandle()
	if c.setup != nil {
		c.setup(ctx, h)
	}
	want := []sdk.InboundChannelMessage{c.want}
	if c.barrier != nil {
		want = append(want, *c.barrier)
	}
	for i := range want {
		want[i].ChannelID = ChannelID
	}
	check := func(wait bool) {
		t.Helper()
		for {
			mu.Lock()
			snapshot := slices.Clone(got)
			mu.Unlock()
			sameEnvelope := func(a, b sdk.InboundChannelMessage) bool {
				a.LoadAttachment, b.LoadAttachment = nil, nil
				a.Attachments, b.Attachments = nil, nil
				return reflect.DeepEqual(a, b)
			}
			if slices.EqualFunc(snapshot, want, sameEnvelope) {
				return
			}
			if !wait || len(snapshot) >= len(want) || !slices.EqualFunc(snapshot, want[:len(snapshot)], sameEnvelope) {
				t.Fatalf("inbound = %+v, want %+v", snapshot, want)
			}
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatalf("inbound = %+v, want %+v: %v", snapshot, want, ctx.Err())
			}
		}
	}
	c.deliver(ctx)
	check(c.asynchronous)
	if c.replay != nil {
		c.replay()
		check(false)
	}
	verifyAttachments := func() {
		mu.Lock()
		snapshot := slices.Clone(got)
		mu.Unlock()
		for i, msg := range snapshot {
			attachments := msg.Attachments
			if msg.LoadAttachment != nil {
				att, err := msg.LoadAttachment(ctx)
				if err != nil {
					t.Fatal(err)
				}
				attachments = append(attachments, att)
			}
			if !slices.EqualFunc(attachments, want[i].Attachments, func(a, b sdk.InboundAttachment) bool {
				return a.Name == b.Name && a.MIME == b.MIME && bytes.Equal(a.Data, b.Data)
			}) {
				t.Fatalf("attachments = %+v, want %+v", attachments, want[i].Attachments)
			}
		}
	}
	if c.checkAttachments != nil {
		c.checkAttachments(verifyAttachments)
	} else {
		verifyAttachments()
	}
	runOperations(t, ctx, h, c.caps, c.want, c.reaction, c.remoteMedia, c.imageMedia, c.voiceNote, c.exercise)
	if c.followUp != nil {
		c.followUp(ctx, h)
		check(false)
	}
	closeHandle()
	h.Close()
	c.afterClose(ctx)
	check(false)
}

func connect(t *testing.T, ctx context.Context, p sdk.ChannelPluginWithCapabilities, cfg map[string]any, caps sdk.ChannelCapabilities, onMessage func(sdk.InboundChannelMessage)) sdk.ChannelHandle {
	t.Helper()
	if got := p.Capabilities(); got != caps {
		t.Fatalf("capabilities = %+v, want %+v", got, caps)
	}
	h, err := p.Connect(ctx, ChannelID, cfg, onMessage)
	if err != nil {
		t.Fatal(err)
	}
	if h.ID() != ChannelID {
		h.Close()
		t.Fatalf("handle ID = %q", h.ID())
	}
	if err := sdk.ValidateChannelCapabilityContract(caps, h); err != nil {
		h.Close()
		t.Fatal(err)
	}
	return h
}

func Run(t *testing.T, f Fixture) {
	t.Helper()
	wire := &transport{t: t, pending: f.Setup}
	if f.AsyncSetup {
		wire.setupDone = make(chan struct{})
	}
	bind := f.Install(&http.Client{Transport: wire})
	deliver := func(replay bool, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		f.Webhook(ChannelID, w, f.Inbound(replay))
		if w.Code != status {
			t.Fatalf("webhook status = %d, want %d: %s", w.Code, status, w.Body.String())
		}
	}
	var replay func()
	if f.Want.EventID != "" {
		replay = func() { deliver(true, http.StatusOK) }
	}
	requests := map[string][]Request{"send": f.Send, "edit": f.Edit, "react": f.React, "unreact": f.Unreact, "thread": f.Thread, "typing": f.Typing, "reply": f.Reply, "media": f.Media, "audio": f.Audio}
	ready := false
	run(t, contract{
		plugin: f.Plugin, cfg: f.Config, caps: f.Capabilities, want: f.Want, reaction: f.Reaction, remoteMedia: f.RemoteMedia, imageMedia: f.ImageMedia,
		setup: func(ctx context.Context, h sdk.ChannelHandle) {
			if f.AsyncSetup {
				select {
				case <-wire.setupDone:
					wire.setupDone = nil
				case <-ctx.Done():
					t.Fatalf("setup did not complete: %v", ctx.Err())
				}
			}
			wire.check(t)
			ready = true
			if bind != nil {
				bind(h)
			}
		},
		deliver: func(context.Context) {
			wire.pending = f.InboundRequests
			deliver(false, http.StatusOK)
			wire.check(t)
		},
		replay: replay,
		checkAttachments: func(verify func()) {
			wire.pending = f.AttachmentRequests
			verify()
			wire.check(t)
		},
		followUp: func(ctx context.Context, h sdk.ChannelHandle) {
			if f.FollowUp != nil {
				f.FollowUp(ctx, h, func(requests []Request, call func()) {
					wire.pending = requests
					call()
					wire.check(t)
				})
			}
		},
		exercise: func(t *testing.T, name string, call func() error) { wire.exercise(t, requests[name], call) },
		beforeClose: func() {
			if ready {
				wire.pending = f.Teardown
				wire.fail = false
			}
		},
		afterClose: func(context.Context) { wire.check(t); deliver(false, http.StatusNotFound) },
	})
}

func runOperations(t *testing.T, ctx context.Context, h sdk.ChannelHandle, caps sdk.ChannelCapabilities, want sdk.InboundChannelMessage, reaction string, remoteMedia, imageMedia, voiceNote bool, exercise func(*testing.T, string, func() error)) {
	t.Helper()
	ctx = sdk.WithChannelReplyTarget(ctx, want.SenderID)
	if reaction == "" {
		reaction = Emoji
	}
	threadID := want.ThreadID
	if threadID == "" {
		threadID = want.EventID
	}
	var mediaPath, mediaMIME string
	if (caps.Media || caps.DirectTextMedia) && !remoteMedia {
		data := []byte(MediaBytes)
		mediaPath, mediaMIME = filepath.Join(t.TempDir(), "fixture.txt"), "text/plain"
		if imageMedia {
			var buf bytes.Buffer
			if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
				t.Fatal(err)
			}
			data = buf.Bytes()
			mediaPath, mediaMIME = filepath.Join(filepath.Dir(mediaPath), "fixture.png"), "image/png"
		}
		if err := os.WriteFile(mediaPath, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ops := []struct {
		name    string
		enabled bool
		call    func() error
	}{
		{"send", true, func() error { return h.Send(ctx, Text) }},
		{"edit", caps.Edit, func() error { return h.(sdk.EditHandle).EditMessage(ctx, want.EventID, Edit) }},
		{"react", caps.Reactions, func() error { return h.(sdk.ReactionHandle).AddReaction(ctx, want.EventID, reaction) }},
		{"unreact", caps.Reactions, func() error { return h.(sdk.ReactionHandle).RemoveReaction(ctx, want.EventID, reaction) }},
		{"thread", caps.Threads, func() error { return h.(sdk.ThreadHandle).SendInThread(ctx, threadID, Text) }},
		{"reply", caps.Reply, func() error { return h.(sdk.ReplyHandle).SendReply(ctx, want.EventID, Text) }},
		{"voice-note", voiceNote, func() error {
			note, ok := h.(sdk.VoiceNoteHandle)
			if !ok {
				return errors.New("missing native voice-note handle")
			}
			return note.SendVoiceNote(ctx, []byte(VoiceBytes), "ogg", sdk.VoiceNoteMetadata{DurationSeconds: 1.25, Waveform: []byte{0, 128, 255}})
		}},
		{"audio", caps.Audio, func() error { return h.(sdk.AudioHandle).SendAudio(ctx, []byte(AudioBytes), "mp3") }},
		{"media", caps.Media || caps.DirectTextMedia, func() error {
			path, mime := MediaURL, "image/png"
			if !remoteMedia {
				path, mime = mediaPath, mediaMIME
			}
			return h.(sdk.MediaHandle).SendMedia(ctx, sdk.DirectTextMediaPayload{Text: Text, Media: []sdk.MediaPayloadInput{{Path: path, ContentType: mime}}})
		}},
		{"typing", caps.Typing, func() error { return h.(sdk.TypingHandle).SendTyping(ctx, 5000) }},
	}
	for _, op := range ops {
		if !op.enabled {
			continue
		}
		t.Run(op.name, func(t *testing.T) {
			exercise(t, op.name, op.call)
		})
	}
}

func (wire *transport) exercise(t *testing.T, requests []Request, call func() error) {
	if len(requests) == 0 {
		t.Fatal("advertised operation has no wire fixture")
	}
	wire.pending = requests
	if err := call(); err != nil {
		t.Fatal(err)
	}
	wire.check(t)
	wire.fail = true
	wire.pending = requests
	err := call()
	wire.fail = false
	wire.check(t)
	if err == nil || !strings.Contains(err.Error(), rejected) {
		t.Fatalf("transport failure not surfaced: %v", err)
	}
}

const rejected = "fixture transport rejected request"

type transport struct {
	t         *testing.T
	pending   []Request
	fail      bool
	setupDone chan struct{}
}

func (x *transport) check(t *testing.T) {
	t.Helper()
	if len(x.pending) != 0 {
		t.Fatalf("unused request expectations: %+v", x.pending)
	}
}

func (x *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if len(x.pending) == 0 {
		x.t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected fixture request")
	}
	want := x.pending[0]
	x.pending = x.pending[1:]
	if req.Method != want.Method || !matchPath(req.URL.Path, want.Path) {
		x.t.Errorf("request = %s %s, want %s %s", req.Method, req.URL.Path, want.Method, want.Path)
	}
	if want.BodyContains != "" || want.Check != nil {
		if req.Body == nil {
			x.t.Error("missing request body")
		} else {
			body, err := io.ReadAll(req.Body)
			if err != nil || !strings.Contains(string(body), want.BodyContains) {
				x.t.Errorf("body = %q (%v), want substring %q", body, err, want.BodyContains)
			}
			if want.Check != nil {
				want.Check(req, body)
			}
		}
	}
	if x.fail && len(x.pending) == 0 {
		return nil, errors.New(rejected)
	}
	var body io.ReadCloser = io.NopCloser(strings.NewReader(want.Response))
	if x.setupDone != nil && len(x.pending) == 0 {
		body = setupBody{body, x.setupDone}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: body, Request: req}, nil
}

type setupBody struct {
	io.ReadCloser
	done chan struct{}
}

func (b setupBody) Close() error {
	err := b.ReadCloser.Close()
	close(b.done)
	return err
}
