package main

import (
	"encoding/json"
	"runtime"

	"metiq/internal/gateway/methods"
	nostruntime "metiq/internal/nostr/runtime"
)

func handleDiagnosticsCapabilities(params json.RawMessage) (nostruntime.ControlRPCResult, error) {
	if err := methods.DecodeDiagnosticsCapabilitiesParams(params); err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	capability := func(state, reason string) map[string]string {
		return map[string]string{"state": state, "reason": reason}
	}
	const profiling = "No gateway profiling method is exposed."
	return nostruntime.ControlRPCResult{Result: map[string]any{
		"schemaVersion": 1,
		"agentAttachments": map[string]any{
			"maxBytes": managedImageBytes, "maxCount": managedImageCount, "maxPixels": managedImagePixels,
			"mimeTypes": []string{"image/png", "image/jpeg"}, "inlineOnly": true,
		},
		"process":   map[string]string{"kind": "go", "version": runtime.Version(), "platform": runtime.GOOS, "arch": runtime.GOARCH, "flavor": "aot"},
		"build":     nil,
		"execution": map[string]string{"profile": "compiled-go", "dynamicCode": "not-supported"},
		"capabilities": map[string]any{
			"executableMemory":          map[string]string{"state": "unknown", "scope": "this-process", "declaredPolicy": "The Go daemon does not require JIT executable memory.", "reason": "Host executable-memory policy was not probed."},
			"codeGenerationFromStrings": capability("unavailable", "The Go runtime does not evaluate source strings."),
			"interpreter":               capability("unavailable", "The daemon is a compiled Go binary."),
			"debugger":                  capability("unknown", "External debugger availability was not probed."),
			"cpuProfiling":              capability("unavailable", profiling),
			"heapSampling":              capability("unavailable", profiling),
			"heapSnapshot":              capability("unavailable", profiling),
		},
		"nativeCompatibility": map[string]any{
			"inventory": "not-recorded", "target": map[string]string{"platform": runtime.GOOS, "arch": runtime.GOARCH},
			"modules": []any{}, "qualification": "unverified", "reason": "No native module qualification was performed.",
		},
	}}, nil
}
