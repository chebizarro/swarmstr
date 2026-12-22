package sandbox

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// Backend constructs sandbox runners for a named execution backend.
type Backend interface {
	Name() string
	New(Config) (SandboxRunner, error)
}

type BackendFunc struct {
	BackendName string
	Constructor func(Config) (SandboxRunner, error)
}

func (b BackendFunc) Name() string { return b.BackendName }

func (b BackendFunc) New(cfg Config) (SandboxRunner, error) {
	if b.Constructor == nil {
		return nil, fmt.Errorf("sandbox backend %q has nil constructor", b.Name())
	}
	return b.Constructor(cfg)
}

// CheckBackendAvailability runs an actual launcher probe for the built-in
// enforcing drivers. Registry lookup alone does not establish availability.
func CheckBackendAvailability(ctx context.Context, name string) error {
	backend, err := ResolveBackend(name)
	if err != nil {
		return err
	}
	if backend.Name() == DefaultDriver {
		return CheckDockerAvailability(ctx)
	}
	probe, ok := backend.(interface{ probe(context.Context) error })
	if !ok {
		return fmt.Errorf("sandbox driver %q has no enforcing runtime probe", backend.Name())
	}
	return probe.probe(ctx)
}

// IsNativeDriver identifies drivers whose mounts must come from operator policy.
func IsNativeDriver(name string) bool {
	switch normalizeDriver(name) {
	case "seatbelt", "bwrap":
		return true
	}
	return false
}

var globalBackends = struct {
	sync.RWMutex
	items map[string]Backend
}{items: make(map[string]Backend)}

const DefaultDriver = "docker"

func init() {
	mustRegisterBackend(BackendFunc{BackendName: DefaultDriver, Constructor: func(cfg Config) (SandboxRunner, error) {
		if err := dockerAvailabilityCheck(context.Background()); err != nil {
			return nil, err
		}
		dockerEgressStartupGC()
		return &DockerSandbox{cfg: cfg}, nil
	}})
	mustRegisterBackend(BackendFunc{BackendName: "nop", Constructor: func(cfg Config) (SandboxRunner, error) {
		if !cfg.AllowUnsafeNop {
			return nil, fmt.Errorf("sandbox driver \"nop\" requires explicit allow_unsafe_nop=true")
		}
		if cfg.EgressEnforced {
			return nil, fmt.Errorf("sandbox driver \"nop\" cannot enforce egress: egress_enforced is unsupported without isolation (proxy env vars are trivially bypassable). Use driver=\"docker\" with an enforcing backend, or disable egress_enforced")
		}
		return &NopSandbox{cfg: cfg}, nil
	}})
}

func mustRegisterBackend(backend Backend) {
	if err := RegisterBackend(backend); err != nil {
		panic(err)
	}
}

// RegisterBackend registers a process-wide sandbox backend constructor.
func RegisterBackend(backend Backend) error {
	if backend == nil {
		return fmt.Errorf("sandbox backend is nil")
	}
	name := normalizeDriver(backend.Name())
	if name == "" {
		return fmt.Errorf("sandbox backend name is empty")
	}
	globalBackends.Lock()
	defer globalBackends.Unlock()
	if _, exists := globalBackends.items[name]; exists {
		return fmt.Errorf("sandbox backend %q already registered", name)
	}
	globalBackends.items[name] = backend
	return nil
}

// ResolveBackend returns the backend registered for name. Empty name resolves to Docker.
func ResolveBackend(name string) (Backend, error) {
	driver := normalizeDriver(name)
	if driver == "" {
		driver = DefaultDriver
	}
	globalBackends.RLock()
	backend, ok := globalBackends.items[driver]
	globalBackends.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown sandbox driver %q (valid: %s)", name, strings.Join(RegisteredBackends(), ", "))
	}
	return backend, nil
}

// NewBackendRunner constructs a runner from the registered backend selected by cfg.Driver.
func NewBackendRunner(cfg Config) (SandboxRunner, error) {
	backend, err := ResolveBackend(cfg.Driver)
	if err != nil {
		return nil, err
	}
	return backend.New(cfg)
}

// RegisteredBackends returns registered backend names in sorted order.
func RegisteredBackends() []string {
	globalBackends.RLock()
	defer globalBackends.RUnlock()
	names := make([]string, 0, len(globalBackends.items))
	for name := range globalBackends.items {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func normalizeDriver(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// dockerAvailabilityCheck is the probe used by the docker backend constructor.
// It is a package variable so hermetic unit tests (which only exercise config
// mapping, not container execution) can stub it out instead of depending on a
// warm Docker daemon on the host or CI runner.
var dockerAvailabilityCheck = CheckDockerAvailability

var dockerEgressStartupGC = sync.OnceFunc(func() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := collectOrphanedDockerEgress(ctx); err != nil {
		slog.Warn("sandbox egress startup cleanup incomplete", "error", err)
	}
})

// CheckDockerAvailability verifies that the default isolation backend can accept
// work. It returns an actionable error instead of falling back to host execution.
func CheckDockerAvailability(parent context.Context) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker sandbox unavailable: Docker CLI not found in PATH; install Docker and run `metiq doctor`, or explicitly set extra.sandbox.driver=\"nop\" with allow_unsafe_nop=true only for trusted local work")
	}
	// A cold daemon (e.g. a CI runner that has not touched Docker yet) can take
	// well over 3s to answer its first `docker info`; keep the probe generous so
	// availability checks fail only when the daemon is genuinely unreachable.
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	if output, err := cmd.CombinedOutput(); err != nil {
		detail := strings.TrimSpace(string(output))
		if detail != "" {
			return fmt.Errorf("docker sandbox unavailable: Docker daemon is not ready (%s); start Docker and run `metiq doctor`; untrusted work remains blocked", detail)
		}
		return fmt.Errorf("docker sandbox unavailable: Docker daemon is not ready (%v); start Docker and run `metiq doctor`; untrusted work remains blocked", err)
	}
	return nil
}

// SSHBackend is a registration skeleton for deployments that provide SSH-backed isolation.
type SSHBackend struct {
	NameValue string
	NewRunner func(Config) (SandboxRunner, error)
}

func (b SSHBackend) Name() string {
	if strings.TrimSpace(b.NameValue) == "" {
		return "ssh"
	}
	return b.NameValue
}

func (b SSHBackend) New(cfg Config) (SandboxRunner, error) {
	if b.NewRunner == nil {
		return nil, fmt.Errorf("ssh sandbox backend is not configured")
	}
	return b.NewRunner(cfg)
}
