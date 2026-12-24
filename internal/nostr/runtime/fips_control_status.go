package runtime

import (
	"encoding/json"
	"time"
)

type FIPSControlClientOptions struct {
	ControlSocket     string
	IPv6ControlSocket string
	DialTimeout       time.Duration
}

// FIPSAdapterAvailability describes whether the TUN fields were obtained.
type FIPSAdapterAvailability string

const (
	FIPSAdapterAvailable        FIPSAdapterAvailability = "available"
	FIPSAdapterLegacyCore       FIPSAdapterAvailability = "legacy-core"
	FIPSAdapterNotConfigured    FIPSAdapterAvailability = "not-configured"
	FIPSAdapterUnavailable      FIPSAdapterAvailability = "unavailable"
	FIPSAdapterPermissionDenied FIPSAdapterAvailability = "permission-denied"
	FIPSAdapterInvalidResponse  FIPSAdapterAvailability = "invalid-response"
)

// FIPSStatusSummary combines core status with IPv6 adapter diagnostics.
type FIPSStatusSummary struct {
	Version             string                  `json:"version"`
	Npub                string                  `json:"npub"`
	NodeAddr            string                  `json:"node_addr"`
	IPv6Addr            string                  `json:"ipv6_addr"`
	State               string                  `json:"state"`
	IsLeafOnly          bool                    `json:"is_leaf_only"`
	IsRoot              bool                    `json:"is_root"`
	Root                string                  `json:"root"`
	Persistent          bool                    `json:"persistent"`
	PeerCount           int                     `json:"peer_count"`
	SessionCount        int                     `json:"session_count"`
	LinkCount           int                     `json:"link_count"`
	TransportCount      int                     `json:"transport_count"`
	ConnectionCount     int                     `json:"connection_count"`
	TransportPeerCounts map[string]int          `json:"transport_peer_counts"`
	IPv6Adapter         FIPSAdapterAvailability `json:"ipv6_adapter"`
	TUNState            string                  `json:"tun_state"`
	TUNName             string                  `json:"tun_name"`
	EffectiveIPv6MTU    int                     `json:"effective_ipv6_mtu"`
	ControlSocket       string                  `json:"control_socket"`
	PID                 json.RawMessage         `json:"pid"`
	ExePath             string                  `json:"exe_path"`
	UptimeSecs          json.RawMessage         `json:"uptime_secs"`
	EstimatedMeshSize   *int                    `json:"estimated_mesh_size"`
	Forwarding          FIPSForwardingCounters  `json:"forwarding"`
	Sparklines          map[string][]*float64   `json:"sparklines"`
}

type FIPSForwardingCounters struct {
	DecodeErrorBytes       int64 `json:"decode_error_bytes"`
	DecodeErrorPackets     int64 `json:"decode_error_packets"`
	DeliveredBytes         int64 `json:"delivered_bytes"`
	DeliveredPackets       int64 `json:"delivered_packets"`
	DropMTUExceededBytes   int64 `json:"drop_mtu_exceeded_bytes"`
	DropMTUExceededPackets int64 `json:"drop_mtu_exceeded_packets"`
	DropNoRouteBytes       int64 `json:"drop_no_route_bytes"`
	DropNoRoutePackets     int64 `json:"drop_no_route_packets"`
	DropSendErrorBytes     int64 `json:"drop_send_error_bytes"`
	DropSendErrorPackets   int64 `json:"drop_send_error_packets"`
	ForwardedBytes         int64 `json:"forwarded_bytes"`
	ForwardedPackets       int64 `json:"forwarded_packets"`
	OriginatedBytes        int64 `json:"originated_bytes"`
	OriginatedPackets      int64 `json:"originated_packets"`
	ReceivedBytes          int64 `json:"received_bytes"`
	ReceivedPackets        int64 `json:"received_packets"`
	RouteCrosslinkAscend   int64 `json:"route_crosslink_ascend"`
	RouteCrosslinkDescend  int64 `json:"route_crosslink_descend"`
	RouteDirectPeer        int64 `json:"route_direct_peer"`
	RouteTreeDown          int64 `json:"route_tree_down"`
	RouteTreeDownCross     int64 `json:"route_tree_down_cross"`
	RouteTreeUp            int64 `json:"route_tree_up"`
	TTLExhaustedBytes      int64 `json:"ttl_exhausted_bytes"`
	TTLExhaustedPackets    int64 `json:"ttl_exhausted_packets"`
}
