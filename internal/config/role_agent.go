package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"metiq/internal/store/state"
)

type RoleAgentConfig struct {
	Role           string                 `json:"role"`
	Board          state.FleetBoardConfig `json:"board"`
	SkillsDir      string                 `json:"skills_dir"`
	StateDir       string                 `json:"state_dir"`
	Workspace      string                 `json:"workspace,omitempty"`
	BunkerFile     string                 `json:"bunker_file,omitempty"`
	ClientKeyFile  string                 `json:"client_key_file,omitempty"`
	GitAuthorName  string                 `json:"git_author_name,omitempty"`
	GitAuthorEmail string                 `json:"git_author_email,omitempty"`
	GitRemote      string                 `json:"git_remote,omitempty"`
	Model          string                 `json:"model"`
	ModelBaseURL   string                 `json:"model_base_url,omitempty"`
}

func LoadRoleAgent(path string, rehearsal bool) (RoleAgentConfig, error) {
	var cfg RoleAgentConfig
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("role-agent profile (personal settings are not supported): %w", err)
	}
	if d.Decode(new(any)) != io.EOF {
		return cfg, errors.New("expected one role-agent profile object")
	}
	return cfg, cfg.Validate(rehearsal)
}

func (c RoleAgentConfig) FleetTasks() state.FleetTasksConfig {
	return state.FleetTasksConfig{
		Enabled: true, Board: &c.Board,
		Intake: state.FleetTaskIntakeConfig{Enabled: true, Roles: []string{c.Role}, SkillsDir: c.SkillsDir, MaxConcurrent: 1},
	}
}

func (c RoleAgentConfig) Validate(rehearsal bool) error {
	if !slices.Contains([]string{"worker", "foreman", "clerk", "ops", "reviewer"}, c.Role) {
		return errors.New("role-agent requires exactly one fleet role")
	}
	if !filepath.IsAbs(c.SkillsDir) || !filepath.IsAbs(c.StateDir) || strings.TrimSpace(c.Model) == "" {
		return errors.New("role-agent requires absolute skills_dir and state_dir, and a model")
	}
	if c.Role == "worker" || c.Role == "reviewer" {
		if !filepath.IsAbs(c.Workspace) || filepath.Clean(c.Workspace) == "/" {
			return errors.New("role-agent requires a dedicated absolute workspace")
		}
	} else if c.Workspace != "" {
		return errors.New("this role cannot configure a workspace")
	}
	if c.Role != "worker" && (c.GitAuthorName != "" || c.GitAuthorEmail != "" || c.GitRemote != "") {
		return errors.New("Git profile fields are worker-only")
	}
	if c.ClientKeyFile != "" && (!filepath.IsAbs(c.ClientKeyFile) || filepath.Clean(c.ClientKeyFile) == filepath.Clean(c.BunkerFile)) {
		return errors.New("client_key_file must be an absolute path distinct from bunker_file")
	}
	if rehearsal {
		relay, _ := url.Parse(c.Board.Relay)
		model, _ := url.Parse(c.ModelBaseURL)
		if c.BunkerFile != "" || c.ClientKeyFile != "" || relay == nil || relay.Scheme != "ws" || relay.Hostname() != "127.0.0.1" ||
			relay.Port() == "" || relay.Port() == "10547" || model == nil || model.Scheme != "http" || model.Hostname() != "127.0.0.1" || c.Model != "http" {
			return errors.New("role-agent rehearsal requires an explicit loopback board port and HTTP stub, with no bunker file")
		}
	} else if !filepath.IsAbs(c.BunkerFile) {
		return errors.New("role-agent requires an absolute bunker_file")
	}
	return errors.Join(validateFleetTasks(c.FleetTasks())...)
}
