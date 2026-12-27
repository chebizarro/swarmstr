// Package contractfixture loads checked-in conformance data for Go tests.
package contractfixture

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"

	"metiq/internal/gateway/protocol"
)

type SigningVector struct {
	Name, SeedHex, PublicKeyHex, PreimageHex string
	Connect                                  protocol.ConnectParams
}

func Read(name string) ([]byte, error) {
	_, file, _, _ := runtime.Caller(0)
	return os.ReadFile(filepath.Join(filepath.Dir(file), "../../../../docs/protocols/schema/gateway-v4", name))
}

// MemoryGraphTrace returns the frozen v4 memory graph and sync dialogue.
func MemoryGraphTrace() ([]byte, error) { return Read("traces/memory-graph.jsonl") }

func DeviceVectors() ([]SigningVector, error) {
	raw, err := Read("vectors/device_auth_v3.json")
	if err != nil {
		return nil, err
	}
	var vectors []SigningVector
	err = json.Unmarshal(raw, &vectors)
	return vectors, err
}
