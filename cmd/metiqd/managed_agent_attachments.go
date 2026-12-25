package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
)

const (
	managedImageBytes  = 512 << 10 // aggregate raw input and output; leaves room below the gateway's default 1 MiB frame limit
	managedImageCount  = 4
	managedImagePixels = 1 << 20 // decoded-pixel budget, independent of compressed size
)

// Managed agent uploads are inline raster images, not remote resource requests.
// Decode and normalize them in process, with bounded input, allocation and output.
// Do not shell out, persist source bytes, or forward arbitrary files to a model.
func prepareManagedAgentImages(ctx context.Context, attachments []methods.AttachmentInput) ([]agent.ImageRef, error) {
	if len(attachments) > managedImageCount {
		return nil, fmt.Errorf("invalid request: too many agent attachments")
	}
	var images []agent.ImageRef
	inputLeft, outputLeft, pixelsLeft := managedImageBytes, managedImageBytes, managedImagePixels
	for _, attachment := range attachments {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attachment.Type != "image" || attachment.URL != "" || attachment.Base64 == "" {
			return nil, fmt.Errorf("invalid request: agent attachments must be inline PNG or JPEG images")
		}
		if len(attachment.Base64) > base64.StdEncoding.EncodedLen(inputLeft) {
			return nil, fmt.Errorf("invalid request: agent attachments exceed the byte limit")
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(attachment.Base64)
		if err != nil || len(raw) == 0 || len(raw) > inputLeft {
			return nil, fmt.Errorf("invalid request: invalid or oversized agent attachment data")
		}
		inputLeft -= len(raw)
		var raster func(io.Reader) (image.Image, error)
		var config func(io.Reader) (image.Config, error)
		var encode func(io.Writer, image.Image) error
		switch attachment.MimeType {
		case "image/png":
			config, raster, encode = png.DecodeConfig, png.Decode, png.Encode
		case "image/jpeg":
			config, raster = jpeg.DecodeConfig, jpeg.Decode
			encode = func(w io.Writer, img image.Image) error { return jpeg.Encode(w, img, nil) }
		default:
			return nil, fmt.Errorf("invalid request: unsupported agent attachment media type")
		}
		dimensions, err := config(bytes.NewReader(raw))
		if err != nil || dimensions.Width <= 0 || dimensions.Height <= 0 || dimensions.Width > pixelsLeft/dimensions.Height {
			return nil, fmt.Errorf("invalid request: corrupt or oversized agent attachment image")
		}
		pixelsLeft -= dimensions.Width * dimensions.Height
		decoded, err := raster(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid request: corrupt agent attachment image")
		}
		normalized := managedImageBuffer{remaining: outputLeft}
		if err = encode(&normalized, decoded); err != nil {
			return nil, fmt.Errorf("invalid request: agent attachment exceeds the normalized byte limit")
		}
		outputLeft = normalized.remaining
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		images = append(images, agent.ImageRef{MimeType: attachment.MimeType, Base64: base64.StdEncoding.EncodeToString(normalized.Bytes())})
	}
	return images, nil
}

type managedImageBuffer struct {
	bytes.Buffer
	remaining int
}

func (b *managedImageBuffer) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		return 0, io.ErrShortWrite
	}
	b.remaining -= len(p)
	return b.Buffer.Write(p)
}
