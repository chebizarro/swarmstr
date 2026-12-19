package streamfallback

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestPollOnlyWhenOptedInAndStreamRouteAbsent(t *testing.T) {
	for _, status := range []int{0, 401, 403, 404, 429, 500, 501, 503} {
		for _, optIn := range []bool{false, true} {
			var resp *http.Response
			if status != 0 {
				resp = &http.Response{StatusCode: status}
			}
			sentinel := errors.New("handshake failed")
			calls := 0
			var poll func(context.Context)
			if optIn {
				poll = func(context.Context) { calls++ }
			}
			_, err := Dial(func(context.Context) (int, error) { return 0, Handshake(resp, sentinel) }, poll)(context.Background())
			want := 0
			if optIn && (status == 404 || status == 501) {
				want = 1
			}
			if calls != want || !errors.Is(err, sentinel) {
				t.Errorf("status %d opt-in %t: %d polls (want %d), error %v", status, optIn, calls, want, err)
			}
		}
	}
}
