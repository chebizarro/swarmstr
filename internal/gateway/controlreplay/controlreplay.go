package controlreplay

import "strings"

type Policy int

const (
	None Policy = iota
	EventOnly
	EventAndRequest
)

func MethodPolicy(method string) Policy {
	method = strings.TrimSpace(method)
	// An expired app handle must never return a cached response.
	if strings.HasPrefix(method, "mcp.app.") {
		return None
	}
	if strings.HasPrefix(method, "soulfactory.") {
		return EventAndRequest
	}
	switch method {
	case "chat.submit", "chat.submitStatus":
		// This ledger performs owner-bound replay after current ACL checks.
		// A transport replay cache would bypass those checks.
		return None
	case "memory.get", "memory.list", "memory.put", "memory.record.forget", "memory.graph.get", "memory.graph.link.evidence", "memory.link.put", "memory.link.remove", "memory.entity.resolve", "memory.enrichment.retry":
		// Private projections and expected-head edits always recheck access.
		return None
	case "memory.sync.connect.start", "memory.sync.disconnect", "memory.sync.pair.start", "memory.sync.pair.accept", "memory.sync.pair.confirm", "memory.sync.devices.list":
		// Connection-scoped consent and credentials never enter replay storage.
		return None
	case "memory.sync.status", "memory.sync.retry":
		// Live WebSocket worker state; evaluate admission and transient work anew.
		return None
	case "board.get", "board.data.read":
		// Ticket-bearing responses and ticket-scoped results must stay out of replay storage.
		return None
	case "config.desktopSetCredential":
		// WebSocket-only and never retained in durable replay storage.
		return None
	case "config.desktopPatch":
		// Deduplicate the relay event, never reuse a write result for a new
		// event carrying the same request ID. Its base hash must be checked.
		return EventOnly
	case "secrets.resolve", "secrets.store.list", "secrets.store.set", "secrets.store.delete":
		// Secret responses (including env-kind values) must never enter the
		// durable control-response replay cache.
		return None
	case "subagents.list", "subagents.steer", "subagents.stop":
		// Fresh authorization and run generation on the operator WebSocket.
		return None
	case "tasks.update", "plans.get":
		// A repeated edit must compare the current revision; plan reads must
		// refresh the current approval projection, not a cached response.
		return None
	case "update.hold":
		// A policy write must pass current gateway admission; never replay an old result.
		return None
	case "diagnostics.doctor":
		// This method is a fresh gateway-only observation, never a replay.
		return None
	case "supportedmethods",
		"health",
		"doctor.memory.status",
		"status.get",
		"status",
		"usage.status",
		"usage.cost",
		"channels.status",
		"channels.list",
		"agent.identity.get",
		"gateway.identity.get",
		"agents.list",
		"agents.active",
		"agents.files.list",
		"agents.files.get",
		"models.list",
		"tools.catalog",
		"tools.profile.get",
		"skills.status",
		"skills.bins",
		"plugins.registry.list",
		"plugins.registry.get",
		"plugins.registry.search",
		"node.pair.list",
		"device.pair.list",
		"node.list",
		"node.describe",
		"canvas.get",
		"canvas.list",
		"cron.list",
		"cron.status",
		"cron.runs",
		"exec.approvals.get",
		"exec.approvals.node.get",
		"mcp.list",
		"mcp.get",
		"wizard.status",
		"voicewake.get",
		"tts.status",
		"tts.providers",
		"hooks.list",
		"hooks.info",
		"hooks.check",
		"config.get",
		"config.desktopSchema",
		"config.desktopGet",
		"config.schema",
		"config.schema.lookup",
		"relay.policy.get",
		"security.audit",
		"list.get",
		"chat.history",
		"session.get",
		"sessions.list",
		"sessions.preview",
		"tasks.get",
		"tasks.list",
		"tasks.doctor",
		"tasks.summary",
		"tasks.audit_export",
		"tasks.trace",
		"acp.peers":
		return EventAndRequest
	default:
		return EventOnly
	}
}
