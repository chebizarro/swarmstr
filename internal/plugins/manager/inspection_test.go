package manager

import (
	"context"
	"testing"
	"time"

	"metiq/internal/plugins/sdk"
	"metiq/internal/plugins/trust"
	"metiq/internal/store/state"
)

type retainedFixture struct{ entered, complete chan struct{} }

func (p *retainedFixture) Manifest() sdk.Manifest {
	return sdk.Manifest{ID: "fixture", Version: "1.0.0"}
}
func (p *retainedFixture) Invoke(ctx context.Context, _ sdk.InvokeRequest) (sdk.InvokeResult, error) {
	close(p.entered)
	select {
	case <-p.complete:
		return sdk.InvokeResult{}, nil
	case <-ctx.Done():
		return sdk.InvokeResult{}, ctx.Err()
	}
}
func TestPluginInspectionTrustAndRetainedGeneration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	old := &retainedFixture{entered: make(chan struct{}), complete: make(chan struct{})}
	next := &retainedFixture{}
	m := New(nil)
	m.swapRegistry(map[string]pluginInstance{"fixture": old}, nil, map[string]trust.Level{"fixture": trust.LevelTrusted})
	out, err := m.InspectLocal(state.ConfigDoc{}, "fixture", false)
	if err != nil || out["trust"].(map[string]any)["disposition"] != "clean" {
		t.Fatalf("read projection: %v %v", out, err)
	}
	if _, ok := out["runtimeRetention"]; ok {
		t.Fatal("non-admin retention exposed")
	}
	done := make(chan error, 1)
	go func() { _, err := m.InvokeSurface(ctx, "fixture", "test", nil, nil); done <- err }()
	select {
	case <-old.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	m.swapRegistry(map[string]pluginInstance{"fixture": next}, nil, map[string]trust.Level{"fixture": trust.LevelUntrusted})
	out, err = m.InspectLocal(state.ConfigDoc{}, "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	snap := out["runtimeRetention"].(pluginRetention)
	if len(snap.Predecessors) != 1 || snap.Predecessors[0].Total != 1 || snap.Predecessors[0].AcceptingCalls ||
		out["trust"].(map[string]any)["disposition"] != "review-required" {
		t.Fatalf("snapshot=%+v trust=%+v", snap, out["trust"])
	}
	close(old.complete)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	out, err = m.InspectLocal(state.ConfigDoc{}, "fixture", true)
	if err != nil || len(out["runtimeRetention"].(pluginRetention).Predecessors) != 0 {
		t.Fatalf("retirement: %v %v", out, err)
	}
}
