package conformtest

import (
	"context"
	"slices"
	"testing"
)

// CheckCommandRegistration waits for the initial publication and the
// publication caused by an explicit host registry mutation.
func CheckCommandRegistration(ctx context.Context, t *testing.T, published <-chan []string, initial, updated []string, change func()) {
	t.Helper()
	check := func(want []string) {
		t.Helper()
		select {
		case got := <-published:
			if !slices.Equal(got, want) {
				t.Fatalf("command menu = %v, want %v", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("no command menu publication: %v", ctx.Err())
		}
	}
	check(initial)
	change()
	check(updated)
}
