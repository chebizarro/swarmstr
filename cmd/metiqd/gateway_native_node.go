package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"metiq/internal/gateway/artifacts"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/policy"
	"metiq/internal/workspace"

	"github.com/google/uuid"
)

type nodeRunRef struct {
	NodeID string `json:"node_id"`
	RunID  string `json:"run_id"`
}

type nodeArtifactRequest struct {
	nodeRunRef
	SHA256   string `json:"sha256"`
	MimeType string `json:"mime_type"`
}

type nodeArtifactReceipt struct {
	nodeRunRef
	ArtifactID string `json:"artifact_id"`
	SHA256     string `json:"sha256"`
	Size       int    `json:"size_bytes"`
}

func decodeNativeNode(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func validNodeRef(value string) bool {
	return value != "" && len(value) <= 128 && strings.TrimSpace(value) == value && strings.IndexByte(value, 0) < 0
}

func nativeNodeGateway(reg *nodeInvocationRegistry, config *runtimeConfigStore, fallback ws.RequestHandler) ws.RequestHandler {
	return func(ctx context.Context, frame protocol.RequestFrame) (any, *protocol.ErrorShape) {
		bad := func(err error) (any, *protocol.ErrorShape) {
			return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, err.Error(), nil)
		}
		principal, _ := ws.PrincipalFromContext(ctx)
		conn, _ := ws.ConnectionIDFromContext(ctx)
		rt := ws.RuntimeFromContext(ctx)
		var ref nodeRunRef
		var invoke methods.NodeInvokeRequest
		var progress methods.NodeInvokeProgressRequest
		var result methods.NodeResultRequest
		var upload nodeArtifactRequest
		var err error
		switch frame.Method {
		case methods.MethodNodeInvoke:
			err = decodeNativeNode(frame.Params, &invoke)
			if err == nil {
				invoke, err = invoke.Normalize()
			}
			if invoke.RunID == "" {
				invoke.RunID = uuid.NewString()
			}
			ref = nodeRunRef{invoke.NodeID, invoke.RunID}
		case methods.MethodNodeInvokeCancel:
			err = decodeNativeNode(frame.Params, &ref)
		case methods.MethodNodeInvokeProgress:
			err = decodeNativeNode(frame.Params, &progress)
			if err == nil {
				progress, err = progress.Normalize()
			}
			ref = nodeRunRef{progress.NodeID, progress.InvokeID}
		case methods.MethodNodeInvokeResult, methods.MethodNodeResult:
			err = decodeNativeNode(frame.Params, &result)
			ref = nodeRunRef{result.NodeID, result.RunID}
		case methods.MethodNodeArtifactUpload:
			err = decodeNativeNode(frame.Params, &upload)
			ref = upload.nodeRunRef
		default:
			return fallback(ctx, frame)
		}
		if err != nil {
			return bad(err)
		}
		if !validNodeRef(ref.NodeID) || !validNodeRef(ref.RunID) {
			return bad(fmt.Errorf("invalid node or invocation ID"))
		}
		operator := frame.Method == methods.MethodNodeInvoke || frame.Method == methods.MethodNodeInvokeCancel
		if !operator && (principal.Method != "device-token" || principal.Role != "node" || principal.Subject != ref.NodeID) {
			return bad(fmt.Errorf("paired invocation owner required"))
		}
		var out any
		err = reg.WithActiveNode(ref.NodeID, func() error {
			// Pair admission is checked again at dispatch, including after live removal.
			credential := ""
			cfg := config.Get()
			if operator {
				// Scope admission complements, rather than replaces, the
				// configured control-admin ACL used by the legacy dispatcher.
				in := gatewayControlRPCInbound(principal, frame)
				if decision := policy.EvaluateControlCall(in.FromPubKey, in.Method, in.Authenticated, cfg); !decision.Allowed {
					return fmt.Errorf("forbidden: %s", decision.Reason)
				}
			}
			// Node-only lifecycle methods authorize the paired identity and
			// exact invocation connection, never the operator admin list.
			for _, record := range toRecordSlice(pairingData(cfg)["node_paired"]) {
				if getString(record, "node_id") == ref.NodeID {
					credential = deviceCredentialID(getString(record, "token"))
					if frame.Method == methods.MethodNodeInvoke && !slices.Contains(getStringSlice(record, "commands"), invoke.Command) {
						return fmt.Errorf("command not approved for node")
					}
					break
				}
			}
			if credential == "" || (!operator && principal.DeviceCredentialID != credential) {
				return fmt.Errorf("approved node pairing required")
			}

			// Progress already owns the registry lock internally.
			if frame.Method == methods.MethodNodeInvokeProgress {
				reg.progressEmitMu.Lock()
				defer reg.progressEmitMu.Unlock()
				response, err := reg.AddProgress(progress, conn)
				if err != nil {
					return err
				}
				out = map[string]any{"ok": true, "ignored": !response.Accepted}
				for _, event := range response.Delivered {
					rt.Broadcast(ws.EventNodeInvokeProgress, ws.NodeInvokeProgressPayload{
						TS: time.Now().UnixMilli(), InvokeID: ref.RunID, NodeID: ref.NodeID, Seq: event.Seq, Chunk: event.Chunk,
					})
				}
				return nil
			}

			reg.mu.Lock()
			defer reg.mu.Unlock()
			rec, exists := reg.runs[ref.RunID]
			now := time.Now().UnixMilli()
			if frame.Method == methods.MethodNodeInvoke {
				if exists {
					if rec.nativeConnection == "" || rec.nativeCredential != credential || rec.NodeID != ref.NodeID || rec.Command != invoke.Command ||
						rec.TimeoutMS != invoke.TimeoutMS || !reflect.DeepEqual(rec.Args, invoke.Args) {
						return fmt.Errorf("invocation ID already in use")
					}
					if rec.Status == "queued" && !rt.IsConnectionActive(rec.nativeConnection) {
						rec.Status, rec.Error, rec.UpdatedAt = "error", interruptedNodeRun, now
						if err := reg.persistNativeRun(rec); err != nil {
							return fmt.Errorf("persist interrupted invocation: %w", err)
						}
						reg.runs[ref.RunID] = rec
					}
				} else {
					if len(reg.runs) >= maxNodeInvocations {
						return fmt.Errorf("invocation capacity reached")
					}
					target := rt.NodeInvocationTarget(ref.NodeID, invoke.Command, credential)
					if target == "" {
						return fmt.Errorf("no ready paired node for command")
					}
					rec = nodeInvocationRecord{
						RunID: ref.RunID, NodeID: ref.NodeID, Command: invoke.Command, Args: invoke.Args,
						TimeoutMS: invoke.TimeoutMS, Status: "queued", CreatedAt: now, UpdatedAt: now, nativeConnection: target, nativeCredential: credential,
					}
					if err := reg.persistNativeRun(rec); err != nil {
						return fmt.Errorf("persist invocation reservation: %w", err)
					}
					reg.runs[ref.RunID] = rec
					reg.order = append(reg.order, ref.RunID)
					if !rt.EmitToConnection(target, ws.EventNodeInvokeRequest, map[string]any{
						"run_id": ref.RunID, "node_id": ref.NodeID, "command": invoke.Command, "args": invoke.Args, "deadline_ms": now + int64(invoke.TimeoutMS),
					}) {
						return fmt.Errorf("node delivery unavailable")
					}
				}
				reply := map[string]any{"ok": true, "node_id": rec.NodeID, "run_id": rec.RunID, "command": rec.Command, "status": rec.Status, "created_at": rec.CreatedAt}
				if rec.Status == "ok" || rec.Status == "error" || rec.Status == "cancelled" {
					reply["result"], reply["error"], reply["updated_at"] = rec.Result, rec.Error, rec.UpdatedAt
				}
				out = reply
				return nil
			}

			if !exists || rec.NodeID != ref.NodeID || rec.nativeConnection == "" || rec.nativeCredential != credential || (!operator && (rec.nativeConnection == restoredNodeRun || rec.nativeConnection != conn)) {
				return fmt.Errorf("invocation not found for connection")
			}
			terminal := rec.Status == "ok" || rec.Status == "error" || rec.Status == "cancelled"
			expired := now >= rec.CreatedAt+int64(rec.TimeoutMS)
			switch frame.Method {
			case methods.MethodNodeInvokeCancel:
				if !terminal && !expired && !rec.cancelRequested {
					if !rt.EmitToConnection(rec.nativeConnection, ws.EventNodeInvokeCancel, ref) {
						return fmt.Errorf("node delivery unavailable")
					}
					rec.cancelRequested = true
					reg.runs[ref.RunID] = rec
				}
				out = map[string]any{"ok": true, "node_id": ref.NodeID, "run_id": ref.RunID, "cancel_requested": rec.cancelRequested}
			case methods.MethodNodeArtifactUpload:
				data := ws.NodeArtifactFromContext(ctx)
				if len(data) == 0 || (upload.MimeType != "image/png" && upload.MimeType != "image/jpeg" &&
					upload.MimeType != "video/mp4" && upload.MimeType != "audio/wav" && upload.MimeType != "application/octet-stream") {
					return fmt.Errorf("binary artifact and supported MIME type required")
				}
				sum := sha256.Sum256(data)
				digest := hex.EncodeToString(sum[:])
				if digest != upload.SHA256 {
					return fmt.Errorf("artifact hash mismatch")
				}
				if rec.artifact != nil {
					if rec.artifact.SHA256 != digest {
						return fmt.Errorf("invocation already has an artifact")
					}
					out = rec.artifact
					return nil
				}
				if terminal || expired || rec.cancelRequested {
					return fmt.Errorf("invocation not accepting artifacts")
				}
				store := artifacts.NewStore(filepath.Join(workspace.ResolveWorkspaceDir(cfg, ""), ".metiq", "artifacts"))
				stored, err := store.Put(artifacts.PutRequest{
					Type: "node.capture", Title: rec.Command, MimeType: upload.MimeType, RunID: rec.RunID, AgentID: rec.NodeID,
					Source: "node", Data: data, BindInvocation: true,
				})
				if err != nil {
					return fmt.Errorf("artifact storage failed")
				}
				rec.artifact = &nodeArtifactReceipt{ref, stored.ID, digest, len(data)}
				reg.runs[ref.RunID] = rec
				out = rec.artifact
			default: // result
				if !terminal {
					switch result.Status {
					case "ok", "error", "cancelled":
					default:
						return fmt.Errorf("terminal status required")
					}
					if (expired || rec.cancelRequested) && result.Status != "cancelled" {
						return fmt.Errorf("invocation is cancelled or expired")
					}
					if result.Status == "cancelled" && (result.Error != "cancelled" || result.Result != nil) {
						return fmt.Errorf("invalid cancellation result")
					}
					rec.Status, rec.Result, rec.Error, rec.UpdatedAt = result.Status, result.Result, result.Error, now
					rec.progressPending = nil
					if err := reg.persistNativeRun(rec); err != nil {
						return fmt.Errorf("persist invocation result: %w", err)
					}
					reg.runs[ref.RunID] = rec
				}
				receipt := map[string]any{"ok": true, "node_id": ref.NodeID, "run_id": ref.RunID, "status": rec.Status, "result": rec.Result, "error": rec.Error, "updated_at": rec.UpdatedAt}
				if !terminal {
					rt.Broadcast(ws.EventNodeInvokeResult, receipt)
				}
				out = receipt
			}
			return nil
		})
		if err != nil {
			return bad(err)
		}
		return out, nil
	}
}
