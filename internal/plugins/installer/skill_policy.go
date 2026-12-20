package installer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"metiq/internal/skills"
)

const SkillInstallPolicyEnv = "METIQ_SKILL_INSTALL_POLICY"
const skillPolicyMaxBytes = 64 << 10

type skillWarningKey struct{}

// WithSkillWarningAcknowledgement binds acknowledgement to this invocation,
// not to a flag, a later retry, or policy output.
func WithSkillWarningAcknowledgement(ctx context.Context, ack func(context.Context, SkillInstallPolicyRequest, string) bool) context.Context {
	return context.WithValue(ctx, skillWarningKey{}, ack)
}

// SkillInstallPolicyRequest is the local before_install protocol. Only
// provenance and the selected dependency spec are sent, never ambient config.
type SkillInstallPolicyRequest struct {
	ProtocolVersion int                  `json:"protocolVersion"`
	Event           string               `json:"event"`
	TargetType      string               `json:"targetType"`
	TargetName      string               `json:"targetName"`
	SourcePath      string               `json:"sourcePath"`
	Operation       string               `json:"operation"`
	Provenance      skills.InstallRecord `json:"provenance"`
	Dependency      *skills.InstallSpec  `json:"dependency,omitempty"`
	NodeManager     string               `json:"nodeManager,omitempty"`
}

// CheckSkillInstallPolicy runs an explicitly trusted local executable. It does
// not interpret artifact-provided commands. Failure, rejection, and warnings
// without an acknowledgement surface all deny activation.
func CheckSkillInstallPolicy(ctx context.Context, command string, req SkillInstallPolicyRequest) error {
	executable, err := trustedSkillPolicyExecutable(command)
	if err != nil {
		return err
	}
	req.ProtocolVersion = 1
	req.Event = "before_install"
	req.TargetType = "skill"
	input, err := json.Marshal(req)
	if err != nil || len(input) > skillPolicyMaxBytes {
		return fmt.Errorf("invalid or oversized before_install request")
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, executable)
	cmd.Dir = filepath.Dir(executable)
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = time.Second
	configureSkillPolicyProcess(cmd)
	stdout, stderr := policyOutput{onLimit: cancel}, policyOutput{onLimit: cancel}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || runCtx.Err() != nil || stdout.exceeded || stderr.exceeded {
		return fmt.Errorf("before_install executable failed, timed out, or exceeded its output budget")
	}
	var response struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(stdout.data.Bytes(), &response); err != nil {
		return fmt.Errorf("invalid before_install policy decision")
	}
	if response.Decision == "warn" && len(response.Reason) > 0 && len(response.Reason) <= 4096 {
		if ack, ok := ctx.Value(skillWarningKey{}).(func(context.Context, SkillInstallPolicyRequest, string) bool); ok &&
			ctx.Err() == nil && ack(ctx, req, response.Reason) && ctx.Err() == nil {
			return nil
		}
		return fmt.Errorf("before_install policy warning was not acknowledged")
	}
	if response.Decision != "allow" {
		return fmt.Errorf("before_install policy did not explicitly allow the operation")
	}
	return nil
}

type policyOutput struct {
	data     bytes.Buffer
	exceeded bool
	onLimit  func()
}

func (o *policyOutput) Write(p []byte) (int, error) {
	if len(p) > skillPolicyMaxBytes-o.data.Len() {
		o.exceeded = true
		o.onLimit()
		return 0, errors.New("before_install output limit exceeded")
	}
	return o.data.Write(p)
}
