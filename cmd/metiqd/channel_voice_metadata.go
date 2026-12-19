package main

import (
	"encoding/binary"

	"metiq/internal/plugins/sdk"
)

// Compute duration and up to 256 peak-amplitude samples from 16-bit PCM WAV.
// Encodings we cannot measure accurately are sent as ordinary attachments.
func wavVoiceMetadata(data []byte) sdk.VoiceNoteMetadata {
	none := sdk.VoiceNoteMetadata{}
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return none
	}
	var rate, frameSize int
	var pcm []byte
	for pos := 12; pos+8 <= len(data); {
		tag := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if size < 0 || size > len(data)-pos {
			return none
		}
		chunk := data[pos : pos+size]
		switch tag {
		case "fmt ":
			if len(chunk) < 16 || binary.LittleEndian.Uint16(chunk) != 1 || binary.LittleEndian.Uint16(chunk[14:]) != 16 {
				return none
			}
			rate = int(binary.LittleEndian.Uint32(chunk[4:]))
			frameSize = int(binary.LittleEndian.Uint16(chunk[12:]))
			if frameSize < 2 || frameSize != 2*int(binary.LittleEndian.Uint16(chunk[2:])) {
				return none
			}
		case "data":
			pcm = chunk
		}
		pos += size + size%2
	}
	if rate <= 0 || frameSize == 0 || len(pcm)%frameSize != 0 {
		return none
	}
	frames := len(pcm) / frameSize
	if frames == 0 {
		return none
	}
	waveform := make([]byte, min(256, frames))
	for i := range waveform {
		start := int(int64(i)*int64(frames)/int64(len(waveform))) * frameSize
		end := int(int64(i+1)*int64(frames)/int64(len(waveform))) * frameSize
		peak := 0
		for j := start; j < end; j += 2 {
			sample := int(int16(binary.LittleEndian.Uint16(pcm[j:])))
			peak = max(peak, sample, -sample)
		}
		waveform[i] = byte(peak * 255 / 32768)
	}
	return sdk.VoiceNoteMetadata{DurationSeconds: float64(frames) / float64(rate), Waveform: waveform}
}
