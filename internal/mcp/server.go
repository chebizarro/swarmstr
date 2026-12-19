package mcp

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"metiq/internal/policy"
)

const workspaceReadLimit = 256 << 10

type WorkspaceServerOptions struct {
	Workspace string
	Paths     []string
	Policy    policy.ToolPolicy
}

type workspaceReadArgs struct {
	Path string `json:"path" jsonschema:"An explicitly allowlisted workspace-relative path"`
}

// NewWorkspaceServer exposes snapshots of explicitly named text files. Incoming
// clients never supply an OS path, change the allowlist, or dial the daemon.
func NewWorkspaceServer(opts WorkspaceServerOptions) (*sdk.Server, error) {
	if opts.Workspace == "" || len(opts.Paths) > 32 {
		return nil, fmt.Errorf("workspace and at most 32 explicitly allowlisted files are required")
	}
	root, err := os.OpenRoot(opts.Workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := make(map[string]string, len(opts.Paths))
	for _, name := range opts.Paths {
		if !filepath.IsLocal(name) || filepath.ToSlash(filepath.Clean(name)) != name || strings.ContainsAny(name, "\\\x00") {
			return nil, fmt.Errorf("allowlisted files must be canonical workspace-relative paths")
		}
		for _, part := range strings.Split(name, "/") {
			if strings.HasPrefix(part, ".") {
				return nil, fmt.Errorf("hidden paths cannot be exposed")
			}
		}
		if opts.Policy.Evaluate(policy.ToolPolicyRequest{ToolName: "read_file", Origin: "builtin", Args: map[string]any{"path": name}}).Action != policy.ToolPolicyAllow {
			return nil, fmt.Errorf("workspace policy does not allow reading %q", name)
		}
		text, err := readWorkspaceSnapshot(root, filepath.FromSlash(name))
		if err != nil {
			return nil, fmt.Errorf("snapshot %q: %w", name, err)
		}
		files[name] = text
	}
	server := sdk.NewServer(&sdk.Implementation{Name: "metiq-workspace", Version: "1.0.0"}, nil)
	for name, text := range files {
		uri := (&url.URL{Scheme: "workspace", Path: "/" + name, OmitHost: false}).String()
		server.AddResource(&sdk.Resource{Name: name, URI: uri, MIMEType: "text/plain"}, func(_ context.Context, _ *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: uri, MIMEType: "text/plain", Text: text}}}, nil
		})
	}
	sdk.AddTool(server, &sdk.Tool{Name: "read_file", Description: "Read an explicitly allowlisted workspace text snapshot.", Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, _ *sdk.CallToolRequest, args workspaceReadArgs) (*sdk.CallToolResult, any, error) {
		text, ok := files[args.Path]
		if !ok {
			return nil, nil, fmt.Errorf("workspace file is not allowlisted")
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil, nil
	})
	return server, nil
}

func readWorkspaceSnapshot(root *os.Root, name string) (string, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > workspaceReadLimit {
		return "", fmt.Errorf("not a bounded regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() {
		return "", fmt.Errorf("workspace file changed during snapshot")
	}
	data, err := io.ReadAll(io.LimitReader(f, workspaceReadLimit+1))
	if err != nil {
		return "", err
	}
	if len(data) > workspaceReadLimit || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", fmt.Errorf("not a bounded UTF-8 text file")
	}
	return string(data), nil
}

func ServeWorkspaceStdio(ctx context.Context, opts WorkspaceServerOptions) error {
	server, err := NewWorkspaceServer(opts)
	if err != nil {
		return err
	}
	return server.Run(ctx, &sdk.StdioTransport{})
}
