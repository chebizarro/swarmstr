// Package streamfallback guards explicit legacy polling modes. A transient
// stream failure or authentication rejection must not turn into polling.
package streamfallback

import (
	"context"
	"errors"
	"net/http"

	"metiq/internal/plugins/sdk"
)

type noEndpoint struct{ error }

func (e noEndpoint) Unwrap() error { return e.error }

// Handshake marks an upgrade failure only if the peer reports that the stream
// endpoint is unsupported. Authentication and service health are separate.
func Handshake(resp *http.Response, err error) error {
	if err != nil && resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		return errors.Join(sdk.ErrChannelAuthentication, err)
	}
	if err != nil && resp != nil && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented) {
		return noEndpoint{err}
	}
	return err
}

// Dial allows an explicitly configured poller only on a confirmed absence of
// the stream endpoint. Poll owns the receive loop until the context is canceled.
func Dial[C any](dial func(context.Context) (C, error), poll func(context.Context)) func(context.Context) (C, error) {
	return func(ctx context.Context) (C, error) {
		c, err := dial(ctx)
		var unsupported noEndpoint
		if poll != nil && ctx.Err() == nil && errors.As(err, &unsupported) {
			poll(ctx)
		}
		return c, err
	}
}
