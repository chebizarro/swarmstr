package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"metiq/internal/agent"
	gatewayws "metiq/internal/gateway/ws"
	mcppkg "metiq/internal/mcp"
	"metiq/internal/plugins/installer"
)

type gatewayMCPInput struct {
	owner        *gatewayws.OperatorInputOwner
	session, run string
}

func (ui gatewayMCPInput) Elicit(ctx context.Context, id mcppkg.CallbackIdentity, p *sdk.ElicitParams) (*sdk.ElicitResult, error) {
	prompt := gatewayws.OperatorInput{
		Kind: "mcp-elicitation", SessionKey: ui.session, RunID: ui.run,
		Server: id.Server, Tool: id.Tool, Message: p.Message, Mode: p.Mode, URL: p.URL,
	}
	var schema *jsonschema.Resolved
	if prompt.Mode != "url" {
		prompt.Mode = "form"
		if p.RequestedSchema != nil {
			raw, err := json.Marshal(p.RequestedSchema)
			if err != nil {
				return nil, fmt.Errorf("invalid MCP form schema")
			}
			var parsed jsonschema.Schema
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return nil, fmt.Errorf("invalid MCP form schema")
			}
			schema, err = parsed.Resolve(nil)
			if err != nil {
				return nil, fmt.Errorf("invalid MCP form schema")
			}
			prompt.Schema = raw
		}
	}
	answer := ui.owner.Ask(ctx, prompt, func(answer gatewayws.OperatorInputAnswer) bool {
		if prompt.Mode == "url" {
			return answer.Content == nil
		}
		raw, err := json.Marshal(answer.Content)
		return answer.Content != nil && err == nil && len(raw) <= 16<<10 && (schema == nil || schema.Validate(answer.Content) == nil)
	})
	return &sdk.ElicitResult{Action: answer.Action, Content: answer.Content}, nil
}

func (gatewayMCPInput) ConfirmSampling(context.Context, mcppkg.CallbackIdentity, string, []agent.LLMMessage, int) (bool, error) {
	return false, nil
}
func (gatewayMCPInput) ConfirmSamplingResult(context.Context, mcppkg.CallbackIdentity, string) (bool, error) {
	return false, nil
}

func withGatewaySkillWarning(ctx context.Context) context.Context {
	owner := gatewayws.CaptureOperatorInputOwner(ctx)
	if owner == nil {
		return ctx
	}
	return installer.WithSkillWarningAcknowledgement(ctx, func(ctx context.Context, req installer.SkillInstallPolicyRequest, warning string) bool {
		prompt := gatewayws.OperatorInput{Kind: "skill-warning", Message: warning, Target: req.TargetName, Operation: req.Operation, Digest: req.Provenance.Digest}
		return owner.Ask(ctx, prompt, func(a gatewayws.OperatorInputAnswer) bool { return a.Content == nil }).Action == "accept"
	})
}
