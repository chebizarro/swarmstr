package talk

import (
	"metiq/internal/realtimestt"
	"metiq/internal/realtimevoice"
)

// AudioDescriptor describes raw audio at the gateway boundary. Transcription
// has no playback stream and advertises encoding "none" for output.
type AudioDescriptor struct {
	Encoding     string `json:"encoding"`
	SampleRateHz int    `json:"sampleRateHz"`
	Channels     int    `json:"channels"`
}

func validAudio(a AudioDescriptor) bool {
	return a.Encoding != "" && a.Encoding != "none" && a.SampleRateHz > 0 && a.Channels > 0
}

func voiceFormats(p realtimevoice.Provider) (in, out AudioDescriptor, ok bool) {
	if p, ok := p.(interface {
		RelayAudioFormats() (realtimevoice.AudioFormat, realtimevoice.AudioFormat)
	}); ok {
		i, o := p.RelayAudioFormats()
		in = AudioDescriptor{i.Encoding, i.SampleRate, i.Channels}
		out = AudioDescriptor{o.Encoding, o.SampleRate, o.Channels}
	}
	return in, out, validAudio(in) && validAudio(out)
}

func sttFormat(p realtimestt.Provider) (in AudioDescriptor, ok bool) {
	if p, ok := p.(interface {
		RelayAudioFormat() realtimestt.SessionConfig
	}); ok {
		i := p.RelayAudioFormat()
		in = AudioDescriptor{i.Encoding, i.SampleRate, i.Channels}
	}
	return in, validAudio(in)
}

// RelayProviders lists only providers with a declared native relay format.
func (m *SessionManager) RelayProviders() (realtime, transcription []ProviderInfo) {
	if m == nil {
		return nil, nil
	}
	if m.voice != nil {
		for _, p := range m.voice.List() {
			if _, _, ok := voiceFormats(p); ok {
				realtime = append(realtime, ProviderInfo{p.ID(), p.Name(), p.Configured()})
			}
		}
	}
	if m.stt != nil {
		for _, p := range m.stt.List() {
			if _, ok := sttFormat(p); ok {
				transcription = append(transcription, ProviderInfo{p.ID(), p.Name(), p.Configured()})
			}
		}
	}
	return realtime, transcription
}

func providerReady(providers []ProviderInfo) bool {
	for _, p := range providers {
		if p.Configured {
			return true
		}
	}
	return false
}

// Talk session modes advertised by talk.catalog. Both gateway-relay and an
// optionally configured managed-room transport use these pipelines.
var catalogModes = []string{"realtime", "transcription", "stt-tts"}

// Transport availability for talk.catalog. Managed-room readiness is supplied
// by the daemon when a room adapter is configured; browser transports are ready
// once a realtimevoice provider advertises browser-session support.
type transportDescriptor struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	Ready bool   `json:"ready"`
	Note  string `json:"note,omitempty"`
}

// ProviderInfo is a catalog-shaped view of one realtime provider.
type ProviderInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
}

// CatalogInput carries the runtime-resolved provider inventory for the catalog.
type CatalogInput struct {
	// SpeechProviders is tts.Manager.Providers() output (id/name/configured/voices).
	SpeechProviders []map[string]any
	// ActiveSpeech is the active tts provider id from talk/ops config.
	ActiveSpeech string
	// Transcription lists realtimestt providers (empty while unwired).
	Transcription []ProviderInfo
	// Realtime lists realtimevoice providers (empty while unwired).
	Realtime []ProviderInfo
	// BrowserRealtime reports whether any realtime provider supports browser-
	// owned sessions (talk.client.* create). False while unwired.
	BrowserRealtime bool
	// ManagedRoom reports whether the daemon configured a managed-room adapter.
	ManagedRoom bool
}

// BuildCatalog assembles the talk.catalog payload. The speech section reflects
// the live tts manager; the transcription and realtime sections honestly report
// ready:false with empty provider lists while the realtimestt/realtimevoice
// registries carry no providers.
func BuildCatalog(in CatalogInput) map[string]any {
	speech := in.SpeechProviders
	if speech == nil {
		speech = []map[string]any{}
	}
	speechReady := false
	for _, p := range speech {
		if configured, _ := p["configured"].(bool); configured {
			speechReady = true
			break
		}
	}

	transports := []transportDescriptor{
		{ID: "gateway-relay", Owner: "server", Ready: true},
		{ID: "managed-room", Owner: "server", Ready: in.ManagedRoom, Note: managedRoomNote(in.ManagedRoom)},
		{ID: "webrtc", Owner: "browser", Ready: in.BrowserRealtime, Note: browserNote(in.BrowserRealtime)},
		{ID: "provider-websocket", Owner: "browser", Ready: in.BrowserRealtime, Note: browserNote(in.BrowserRealtime)},
	}

	return map[string]any{
		"modes":      catalogModes,
		"transports": transports,
		"brains":     []map[string]any{{"id": "metiq", "name": "metiq agent runtime", "ready": true}},
		"speech": map[string]any{
			"ready":     speechReady,
			"providers": speech,
			"active":    in.ActiveSpeech,
		},
		"transcription": map[string]any{
			"ready":     providerReady(in.Transcription),
			"providers": providerList(in.Transcription),
		},
		"realtime": map[string]any{
			"ready":     providerReady(in.Realtime),
			"providers": providerList(in.Realtime),
		},
	}
}

func managedRoomNote(ready bool) string {
	if ready {
		return ""
	}
	return "managed-room adapter is not configured"
}

func browserNote(ready bool) string {
	if ready {
		return ""
	}
	return "no realtimevoice provider advertises browser-session support"
}

func providerList(in []ProviderInfo) []ProviderInfo {
	if in == nil {
		return []ProviderInfo{}
	}
	return in
}
