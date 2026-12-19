package editoracp

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// OperatorPath is separate from the public gateway and never enabled without
// its configured operator token. Both ends enforce direct loopback access.
const OperatorPath = "/_metiq/editor-acp"

func (s *Server) OperatorHandler(lifetime context.Context, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() || token == "" ||
			r.Header.Get("Origin") != "" ||
			subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "editor ACP requires local operator authentication", http.StatusForbidden)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		_ = s.Serve(ctx, websocket.NetConn(ctx, ws, websocket.MessageBinary))
	})
}

// Bridge copies stdio bytes without interpreting or logging protocol content.
func Bridge(ctx context.Context, endpoint, token string, stdin io.ReadCloser, stdout io.Writer) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.User != nil ||
		u.Port() == "" || !net.ParseIP(u.Hostname()).IsLoopback() || token == "" {
		return errors.New("editor ACP requires a loopback gateway URL and configured operator token")
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = OperatorPath, "", "", ""
	dial, cancel := context.WithTimeout(ctx, 10*time.Second)
	ws, _, err := websocket.Dial(dial, u.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	cancel()
	if err != nil {
		return errors.New("editor ACP could not connect to the local operator gateway")
	}
	stream := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer stream.Close()
	defer stdin.Close()
	uploaded := make(chan error, 1)
	go func() {
		_, err := io.Copy(stream, stdin)
		uploaded <- err
		_ = stream.Close()
	}()
	_, err = io.Copy(stdout, stream)
	_ = stdin.Close()
	_ = stream.Close()
	upErr := <-uploaded
	if upErr == nil || ctx.Err() != nil || err == nil || errors.Is(err, net.ErrClosed) {
		return nil
	}
	if strings.TrimSpace(websocket.CloseStatus(err).String()) == "StatusNormalClosure" {
		return nil
	}
	return errors.New("editor ACP gateway stream ended unexpectedly")
}
