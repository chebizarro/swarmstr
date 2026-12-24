package ws

import (
	"context"
	"log"
	"net/http"
)

type fipsPeerContextKey struct{}

func fipsPeer(req *http.Request) string {
	peer, _ := req.Context().Value(fipsPeerContextKey{}).(string)
	return peer
}

// FIPSHandler mounts only the gateway WebSocket, not the local UI or other
// HTTP routes. The caller must serve it on a FIPS-interface-bound listener.
// resolvePeer admits an actual HTTP server socket address and returns a
// canonical npub for audit; no request header can supply this metadata.
func (r *Runtime) FIPSHandler(resolvePeer func(remoteAddr string) string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, req *http.Request) {
		peer := resolvePeer(req.RemoteAddr)
		if peer == "" {
			http.Error(w, "FIPS peer not admitted", http.StatusForbidden)
			return
		}
		log.Printf("gateway ws: admitted FIPS transport peer=%s remote=%s", peer, req.RemoteAddr)
		r.handleWS(w, req.WithContext(context.WithValue(req.Context(), fipsPeerContextKey{}, peer)))
	})
	return mux
}
