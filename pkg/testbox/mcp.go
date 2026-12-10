package testbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Principal identifies the issuer-qualified owner and repositories granted by its access token.
type Principal struct {
	Owner string
	Repos []string
}

// Verify authenticates a bearer access token for this MCP resource.
type Verify func(context.Context, string) (Principal, error)
type principalKey struct{}
type launchInput struct {
	Repo string `json:"repo"`
	Key  string `json:"key" jsonschema:"Stable launch request key; reuse it on retry."`
}

type boxInput struct {
	Box string `json:"box"`
}

type opInput struct {
	Box         string `json:"box"`
	ID          string `json:"id" jsonschema:"Operation ID unique within this box; reuse on retry."`
	Command     string `json:"command,omitempty"`
	Base        string `json:"base,omitempty"`
	Patch       string `json:"patch,omitempty"`
	PatchBase64 string `json:"patch_base64,omitempty"`
	Target      string `json:"target,omitempty"`
}

var repoPattern = regexp.MustCompile("^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")

func allowed(p Principal, repo string) bool {
	return p.Owner != "" && slices.Contains(p.Repos, repo) && repoPattern.MatchString(repo) && !slices.Contains(strings.Split(repo, "/"), "..") && !slices.Contains(strings.Split(repo, "/"), ".")
}

func tool[T any](server *mcp.Server, name, desc string, fn func(context.Context, Principal, T) (any, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		p, _ := ctx.Value(principalKey{}).(Principal)
		v, err := fn(ctx, p, in)
		if err != nil {
			return nil, nil, err
		}
		data, err := json.Marshal(v)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, nil
	})
}

// Handler serves stateless MCP requests and OAuth protected-resource metadata.
func Handler(s *Service, ops Operations, verify Verify, resource, issuer string) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "runs-fleet-testbox", Version: "1"}, nil)
	owned := func(ctx context.Context, p Principal, id string) (Box, error) {
		b, err := s.Owned(ctx, p.Owner, id)
		if err == nil && !allowed(p, b.Repo) {
			return Box{}, ErrMissing
		}
		return b, err
	}
	tool(server, "launch", "Dispatch one fresh CI job for an authorized repository.", func(ctx context.Context, p Principal, in launchInput) (any, error) {
		if !allowed(p, in.Repo) {
			return nil, ErrMissing
		}
		return s.Launch(ctx, p.Owner, in.Repo, in.Key)
	})
	tool(server, "connect", "Read the current state of your TestBox job.", func(ctx context.Context, p Principal, in boxInput) (any, error) {
		b, err := owned(ctx, p, in.Box)
		if err != nil {
			return nil, err
		}
		return s.Poll(ctx, b.ID)
	})
	tool(server, "stop", "Request termination of this job and its instance.", func(ctx context.Context, p Principal, in boxInput) (any, error) {
		b, err := owned(ctx, p, in.Box)
		if err != nil {
			return nil, err
		}
		return s.Stop(ctx, b.ID)
	})
	for name, description := range map[string]string{"run": "Execute a shell command in the prepared CI workspace.", "sync": "Apply the complete git binary diff against the specified base commit.", "host_stats": "Sample CPU, processes, memory and disk while a test runs.", "cancel": "Cancel the active command identified by target."} {
		tool(server, name, description, func(ctx context.Context, p Principal, in opInput) (any, error) {
			b, err := owned(ctx, p, in.Box)
			if err != nil {
				return nil, err
			}
			r := testboxguest.Request{ID: in.ID, Kind: name, Command: in.Command, Base: in.Base, Patch: in.Patch, PatchBase64: in.PatchBase64, Target: in.Target}
			err = s.Submit(ctx, ops, b, r)
			return map[string]string{"operation": in.ID}, err
		})
	}
	tool(server, "result", "Read the operation result, or pending while it runs.", func(ctx context.Context, p Principal, in opInput) (any, error) {
		b, err := owned(ctx, p, in.Box)
		if err != nil {
			return nil, err
		}
		value, err := s.Result(ctx, ops, b, in.ID)
		if err == nil && value == nil {
			return map[string]bool{"pending": true}, nil
		}
		return value, err
	})
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 2 * testboxguest.MaxRequest})
	mux := http.NewServeMux()
	metadata := "/.well-known/oauth-protected-resource/mcp"
	mux.HandleFunc("GET "+metadata, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": resource, "authorization_servers": []string{issuer}, "scopes_supported": []string{"testbox"}})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var p Principal
		var err error
		if ok && token != "" {
			p, err = verify(r.Context(), token)
		} else {
			err = errors.New("missing access token")
		}
		if err != nil || p.Owner == "" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s%s", scope="testbox"`, strings.TrimSuffix(resource, "/mcp"), metadata))
			http.Error(w, "valid TestBox access token required", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2*testboxguest.MaxRequest)
		transport.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
	return mux
}
