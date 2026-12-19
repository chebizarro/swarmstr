package main

import (
	"context"
	"sort"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/transcripts"
	"metiq/internal/gateway/ws"
)

func meetingTranscriptGateway(archive *transcripts.Archive, next ws.RequestHandler) ws.RequestHandler {
	return func(ctx context.Context, req protocol.RequestFrame) (any, *protocol.ErrorShape) {
		if methods.IsMeetingTranscriptMethod(req.Method) {
			if archive == nil {
				return nil, protocol.NewError(protocol.ErrorCodeUnavailable, "meeting transcript provider not configured", nil)
			}
			principal, _ := ws.PrincipalFromContext(ctx)
			if principal.Role != "operator" || !principal.Authenticated || !principal.ScopesEnforced {
				return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, "authenticated operator required", nil)
			}
			return archive.Call(req.Method, req.Params)
		}
		result, shape := next(ctx, req)
		if req.Method == methods.MethodSupportedMethods && archive != nil && shape == nil {
			if names, ok := result.([]string); ok {
				names = methods.WithMeetingTranscriptMethods(append([]string(nil), names...))
				sort.Strings(names)
				return names, nil
			}
		}
		return result, shape
	}
}
