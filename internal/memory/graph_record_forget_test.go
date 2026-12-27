package memory

import (
	"errors"
	"testing"
)

func TestForgetMemoryVersionFencesAdmission(t *testing.T) {
	for _, tc := range []struct {
		name string
		open graphContractConstructor
	}{
		{"sqlite", func(t *testing.T) graphContractFixture { f, _ := sqliteGraphFixture(t); return f }},
		{"json-fts", jsonGraphContractFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.open(t)
			store := graphContractStore(t, f)
			ctx := t.Context()
			part := PartitionBinding{OwnerPubKey: testResidentPubKey, AgentID: "main"}
			key, err := part.Key(MemoryRecordScopeUser)
			if err != nil {
				t.Fatal(err)
			}
			actor := GraphActor{ID: "operator:fixture", Admin: true, ManualOperator: true, AgentID: "main", PartitionKey: key}
			write := WithMemoryWriteActor(ctx, actor)
			if err := f.write(write, MemoryRecord{ID: "forget-fence", Text: "before", Scope: MemoryRecordScopeUser}); err != nil {
				t.Fatal(err)
			}
			binding := AccessBinding{PartitionBinding: part, Operator: true, Admin: true, Agents: []string{"main"}}
			original, found, err := ReadAdmittedMemory(ctx, store, NewMemoryAccess(binding), "forget-fence")
			if err != nil || !found {
				t.Fatalf("seed not admitted: %v, %v", found, err)
			}

			// Inject a successor precisely at the pre-write admission recheck.
			var after MemoryRecord
			var mutateErr error
			checks := 0
			binding.Available = func() bool {
				checks++
				if checks == 2 {
					after, mutateErr = store.UpdateMemoryRecord(write, original.ID, map[string]any{"text": "after"})
				}
				return true
			}
			if _, _, err := ForgetMemoryVersion(ctx, store, NewMemoryAccess(binding), actor, original.ID, original.TextRevision()); !errors.Is(err, ErrGraphReadChanged) {
				t.Fatalf("expected changed generation, got %v after %d checks", err, checks)
			}
			if mutateErr != nil || after.ID == "" {
				t.Fatalf("successor was not written: %v", mutateErr)
			}
			binding.Available = nil
			if got, ok, err := ReadAdmittedMemory(ctx, store, NewMemoryAccess(binding), after.ID); err != nil || !ok || got.Text != "after" {
				t.Fatalf("successor was changed: %+v, %v, %v", got, ok, err)
			}
			if _, ok, err := ReadAdmittedMemory(ctx, store, NewMemoryAccess(binding).ForHistory(true), original.ID); err != nil || !ok {
				t.Fatalf("original was forgotten despite stale admission: %v, %v", ok, err)
			}
		})
	}
}
