package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// A node artifact is one WS binary message: UTF-8 request envelope, LF, raw
// bytes. The overall frame also counts toward the connection's maxPayload.
const NodeArtifactMaxBytes = 512 << 10
const nodeArtifactMaxHeader = 4096

func SplitNodeArtifactFrame(frame []byte) (header, data []byte, err error) {
	header, data, ok := bytes.Cut(frame, []byte{'\n'})
	if !ok || len(header) == 0 || len(header) > nodeArtifactMaxHeader || len(data) == 0 || len(data) > NodeArtifactMaxBytes {
		return nil, nil, fmt.Errorf("invalid node artifact frame length")
	}
	return header, data, nil
}

func EncodeNodeArtifactFrame(req RequestFrame, data []byte) ([]byte, error) {
	header, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(header) > nodeArtifactMaxHeader || len(data) == 0 || len(data) > NodeArtifactMaxBytes {
		return nil, fmt.Errorf("invalid node artifact frame length")
	}
	return append(append(header, '\n'), data...), nil
}
