package memory

import (
	"context"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
)

func validSyncSpaceKey(key string) bool {
	a, b, ok := strings.Cut(key, ":")
	return ok && syncHex(a) && syncHex(b)
}
func validSyncOutcome(v SyncRelayOutcome) bool {
	u, err := url.Parse(v.RelayURL)
	return validSyncSpaceKey(v.Space) && syncHex(v.EventID) && v.Attempts >= 0 && err == nil && u.Host != "" && (u.Scheme == "wss" || u.Scheme == "ws")
}
func validSyncDevice(v SyncDevice) bool {
	return validSyncSpaceKey(v.Space) && validGraphDiskID(v.ID) && len(v.Label) <= 256 && !v.PairedAt.IsZero()
}
func validateReplicaLedger(s *jsonGraphSnapshot) error {
	events := map[[2]string]SyncStoredEvent{}
	ops := map[[2]string]syncStoredOperation{}
	pending := map[[3]string]bool{}
	waiting := map[[2]string]bool{}
	count := map[string]int{}
	for _, e := range s.SyncEvents {
		k := [2]string{e.Space, e.ID}
		if events[k].ID != "" || !validSyncSpaceKey(e.Space) || !syncHex(e.ID) {
			return invalidGraph("invalid sync event identity")
		}
		switch e.State {
		case "invalid":
			if e.Event != nil {
				return invalidGraph("invalid sync event retains body")
			}
		case "sealed", "pending", "unverified", "replaced", "applied":
			if e.Event == nil && e.State != "applied" {
				return invalidGraph("missing held sync event")
			}
		default:
			return invalidGraph("invalid sync event disposition")
		}
		if e.Event != nil && (e.Event.ID.Hex() != e.ID || e.Event.Kind != e.Kind || e.Event.CreatedAt != e.At || !strings.HasPrefix(e.Space, e.Event.PubKey.Hex()+":")) {
			return invalidGraph("held sync event metadata mismatch")
		}
		events[k] = e
	}
	waitingSigner := map[[2]string]bool{}
	for _, work := range s.SyncSignerWork {
		k := [2]string{work.Space, work.ID}
		if waitingSigner[k] || !validSyncSpaceKey(work.Space) || work.At.IsZero() {
			return invalidGraph("invalid sync signer work")
		}
		if work.EventID == "" {
			if !syncUUID(work.ID) {
				return invalidGraph("invalid sync signer work id")
			}
		} else {
			e := events[k]
			if work.EventID != work.ID || (e.State != "sealed" && e.State != "unverified") {
				return invalidGraph("invalid sync signer event reference")
			}
		}
		for _, ref := range work.Refs {
			if !ref.valid() {
				return invalidGraph("invalid sync signer work reference")
			}
		}
		waitingSigner[k] = true
	}
	for _, o := range s.SyncOperations {
		k := [2]string{o.Space, o.ID}
		e := events[[2]string{o.Space, o.Order.ID.Hex()}]
		if ops[k].ID != "" || e.ID == "" || e.At != o.Order.At || e.State == "invalid" || (!syncHex(o.ID) && !syncUUID(o.ID)) {
			return invalidGraph("invalid sync operation identity")
		}
		switch o.State {
		case "revoked":
			if slices.ContainsFunc(o.ErasedRefs, func(id string) bool { return !syncUUID(id) }) ||
				slices.ContainsFunc(o.DeferredRevokes, func(id string) bool { return !syncUUID(id) }) || o.HeadVersion != "" && !syncUUID(o.HeadVersion) {
				return invalidGraph("invalid revoked sync references")
			}
			if o.Head != nil || len(o.Op.Body) != 0 && string(o.Op.Body) != "null" {
				return invalidGraph("revoked sync operation retains body")
			}
		case "applied", "pending", "conflict":
			if o.Head == nil {
				if !o.Op.valid() || o.Op.OperationID != o.ID {
					return invalidGraph("invalid stored operation envelope")
				}
				if _, err := decodeSyncLogBody(o.Op.Kind, o.Op.Body); err != nil {
					return err
				}
			} else if !o.Head.Verified || o.ID != e.ID || o.Head.Order != o.Order || (o.Head.Record != nil && !o.Head.Record.valid()) {
				return invalidGraph("invalid stored sync head")
			}
		default:
			return invalidGraph("invalid sync operation state")
		}
		if o.State == "pending" {
			count[o.Space]++
		}
		ops[k] = o
	}
	for _, p := range s.SyncPending {
		k := [3]string{p.Space, p.Missing, p.ID}
		op := [2]string{p.Space, p.ID}
		dep := strings.TrimPrefix(strings.TrimPrefix(p.Missing, "op:"), "workspace:")
		if pending[k] || ops[op].State != "pending" || !syncUUID(dep) {
			return invalidGraph("invalid sync pending dependency")
		}
		pending[k] = true
		waiting[op] = true
	}
	for k, o := range ops {
		if (o.State == "pending") != waiting[k] || count[o.Space] > syncPendingLimit {
			return invalidGraph("invalid sync pending count")
		}
	}
	outcomes := map[[3]string]bool{}
	for _, v := range s.SyncOutcomes {
		k := [3]string{v.Space, v.EventID, v.RelayURL}
		if outcomes[k] || !validSyncOutcome(v) {
			return invalidGraph("invalid sync outcome")
		}
		outcomes[k] = true
	}
	devices := map[string]bool{}
	for _, v := range s.SyncDevices {
		if devices[v.ID] || !validSyncDevice(v) {
			return invalidGraph("invalid sync device")
		}
		devices[v.ID] = true
	}
	return nil
}

func replaceSyncSpace[T any](old []T, next []T, space string, key func(T) string) []T {
	res := make([]T, 0, len(old)+len(next))
	for _, v := range old {
		if key(v) != space {
			res = append(res, v)
		}
	}
	return append(res, next...)
}
func (r *syncReplica) materialize() {
	key := r.space.key()
	events := make([]SyncStoredEvent, 0, len(r.events))
	for _, id := range sortedSyncKeys(r.events) {
		events = append(events, r.events[id])
	}
	ops := make([]syncStoredOperation, 0, len(r.ops))
	for _, id := range sortedSyncKeys(r.ops) {
		ops = append(ops, r.ops[id])
	}
	var pending []syncPendingDependency
	for _, dep := range sortedSyncKeys(r.pending) {
		for _, id := range r.waiters(dep) {
			pending = append(pending, syncPendingDependency{key, dep, id})
		}
	}
	objects := make([]SyncObject, 0, len(r.objects))
	for _, v := range r.objects {
		objects = append(objects, v)
	}
	slices.SortFunc(objects, func(a, b SyncObject) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		return strings.Compare(a.ObjectID, b.ObjectID)
	})
	s := r.graph
	s.SyncEvents = replaceSyncSpace(s.SyncEvents, events, key, func(v SyncStoredEvent) string { return v.Space })
	s.SyncOperations = replaceSyncSpace(s.SyncOperations, ops, key, func(v syncStoredOperation) string { return v.Space })
	s.SyncPending = replaceSyncSpace(s.SyncPending, pending, key, func(v syncPendingDependency) string { return v.Space })
	s.SyncObjects = replaceSyncSpace(s.SyncObjects, objects, key, func(v SyncObject) string { return v.Space })
	s.SyncPublications = slices.DeleteFunc(s.SyncPublications, func(p syncPublication) bool {
		e, held := r.events[p.Event.ID.Hex()]
		return p.Space == key && held && e.Event == nil
	})
}
func sortedSyncKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (g *JSONGraph) syncReceiveTransaction(ctx context.Context, space MemorySpace, fn func(*syncReplica) error) error {
	return g.syncTransaction(ctx, space, fn)
}

func (g *JSONGraph) syncTransaction(ctx context.Context, space MemorySpace, fn func(*syncReplica) error) error {
	g.writer.Lock()
	defer g.writer.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	old := g.current.Load()
	if old == nil {
		return os.ErrClosed
	}
	if g.lock == nil {
		return &GraphUnavailableError{"read-only authority"}
	}
	s := old.copy()
	r := newSyncReplica(space, s)
	if err := fn(r); err != nil {
		return err
	}
	if reflect.DeepEqual(old, s) && syncLedgerUnchanged(old, r) {
		return nil
	}
	r.materialize()
	s.Generation++
	return g.commit(ctx, s)
}

func syncLedgerUnchanged(old *jsonGraphSnapshot, r *syncReplica) bool {
	space := r.space.key()
	events, ops, objects, pending := len(r.events), len(r.ops), len(r.objects), 0
	for _, ids := range r.pending {
		pending += len(ids)
	}
	for _, v := range old.SyncEvents {
		if v.Space != space {
			continue
		}
		if !reflect.DeepEqual(v, r.events[v.ID]) {
			return false
		}
		events--
	}
	for _, v := range old.SyncOperations {
		if v.Space != space {
			continue
		}
		if !reflect.DeepEqual(v, r.ops[v.ID]) {
			return false
		}
		ops--
	}
	for _, v := range old.SyncObjects {
		if v.Space != space {
			continue
		}
		if v != r.objects[SyncRef{v.Kind, v.ObjectID}] {
			return false
		}
		objects--
	}
	for _, v := range old.SyncPending {
		if v.Space != space {
			continue
		}
		if !r.pending[v.Missing][v.ID] {
			return false
		}
		pending--
	}
	return events == 0 && ops == 0 && objects == 0 && pending == 0
}

func (g *JSONGraph) SyncEvents(ctx context.Context, space MemorySpace) ([]SyncStoredEvent, error) {
	s, err := g.syncRead(ctx, space)
	if err != nil {
		return nil, err
	}
	var out []SyncStoredEvent
	for _, e := range s.SyncEvents {
		if e.Space == space.key() {
			if e.Event != nil {
				v := *e.Event
				v.Tags = copySyncTags(v.Tags)
				e.Event = &v
			}
			out = append(out, e)
		}
	}
	return out, nil
}
func (g *JSONGraph) SyncReplicaStatus(ctx context.Context, space MemorySpace) (SyncReplicaStatus, error) {
	s, err := g.syncRead(ctx, space)
	if err != nil {
		return SyncReplicaStatus{}, err
	}
	return newSyncReplica(space, s).status(), nil
}
func (g *JSONGraph) syncRead(ctx context.Context, space MemorySpace) (*jsonGraphSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !space.valid() {
		return nil, ErrSyncIneligible
	}
	s := g.current.Load()
	if s == nil {
		return nil, os.ErrClosed
	}
	return s, nil
}
func (g *JSONGraph) SyncOutcomes(ctx context.Context, space MemorySpace) ([]SyncRelayOutcome, error) {
	s, err := g.syncRead(ctx, space)
	if err != nil {
		return nil, err
	}
	var out []SyncRelayOutcome
	for _, v := range s.SyncOutcomes {
		if v.Space == space.key() {
			if v.DueAt != nil {
				t := *v.DueAt
				v.DueAt = &t
			}
			out = append(out, v)
		}
	}
	return out, nil
}
func (g *JSONGraph) SyncDevices(ctx context.Context, space MemorySpace) ([]SyncDevice, error) {
	s, err := g.syncRead(ctx, space)
	if err != nil {
		return nil, err
	}
	var out []SyncDevice
	for _, v := range s.SyncDevices {
		if v.Space == space.key() {
			out = append(out, v)
		}
	}
	return out, nil
}
func (g *JSONGraph) RecordSyncOutcome(ctx context.Context, space MemorySpace, v SyncRelayOutcome) error {
	v.Space = space.key()
	if !space.valid() || !validSyncOutcome(v) {
		return ErrSyncIneligible
	}
	return g.syncTransaction(ctx, space, func(r *syncReplica) error {
		x := slices.Clone(r.graph.SyncOutcomes)
		i := slices.IndexFunc(x, func(o SyncRelayOutcome) bool {
			return o.Space == v.Space && o.EventID == v.EventID && o.RelayURL == v.RelayURL
		})
		if i < 0 {
			x = append(x, v)
		} else {
			x[i] = v
		}
		r.graph.SyncOutcomes = x
		return nil
	})
}
func (g *JSONGraph) RecordSyncDevice(ctx context.Context, space MemorySpace, v SyncDevice) error {
	v.Space = space.key()
	if !space.valid() || !validSyncDevice(v) {
		return ErrSyncIneligible
	}
	return g.syncTransaction(ctx, space, func(r *syncReplica) error {
		x := slices.Clone(r.graph.SyncDevices)
		i := slices.IndexFunc(x, func(o SyncDevice) bool { return o.ID == v.ID })
		if i < 0 {
			x = append(x, v)
		} else if x[i].Space == v.Space {
			x[i] = v
		} else {
			return ErrGraphConflict
		}
		r.graph.SyncDevices = x
		return nil
	})
}

func (g *JSONGraph) syncLookupEvent(ctx context.Context, space MemorySpace, id string) (string, bool, error) {
	s, err := g.syncRead(ctx, space)
	if err != nil {
		return "", false, err
	}
	for _, e := range s.SyncEvents {
		if e.Space == space.key() && e.ID == id {
			return e.State, true, nil
		}
	}
	return "", false, nil
}
