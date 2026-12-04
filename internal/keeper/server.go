package keeper

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jorisdejosselin/fork-keeper/skill"
)

const instructions = `Keeps the user's forks of other people's projects: what exists, why, and whether each still follows upstream.
Every fork lives in one GitHub organization. Its joict branch holds only a recipe: .fork.yaml and patch files applied to upstream's newest release.
Call guide before creating or changing a fork. Changes to a fork's recipe are always pull requests for the user to merge.`

// Tokens maps a client name to the hash of its bearer token.
type Tokens map[string][32]byte

// LoadTokens reads a mounted secret: file name = client, content = token.
func LoadTokens(dir string) (Tokens, error) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	t := Tokens{}
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".") || e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		v := strings.TrimSpace(string(b))
		if len(v) < 32 {
			return nil, fmt.Errorf("token %s is shorter than 32 characters", e.Name())
		}
		t[strings.ToLower(strings.TrimPrefix(e.Name(), "TOKEN_"))] = sha256.Sum256([]byte(v))
	}
	if len(t) == 0 {
		return nil, errors.New("no tokens found in " + dir)
	}
	return t, nil
}

func (t Tokens) ok(r *http.Request) bool {
	tok, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || tok == "" {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	match := 0
	for _, want := range t {
		match |= subtle.ConstantTimeCompare(sum[:], want[:])
	}
	return match == 1
}

// Handler serves /mcp (bearer token) and /healthz.
func Handler(s *Service, tokens Tokens, version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	srv := NewMCP(s, version)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if !tokens.ok(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
	return mux
}

type NameIn struct {
	Name string `json:"name" jsonschema:"Fork repository name in the organization"`
}
type AdoptIn struct {
	Name   string `json:"name" jsonschema:"Repository in the organization that already has a joict branch with .fork.yaml"`
	Builds bool   `json:"builds" jsonschema:"false for a fork that only carries an upstream pull request (follow none)"`
}
type LinkIn struct {
	Fork   string `json:"fork" jsonschema:"Fork repository name"`
	Branch string `json:"branch" jsonschema:"Branch in the fork to propose upstream"`
}
type RecordIn struct {
	Fork string `json:"fork" jsonschema:"Fork repository name"`
	File string `json:"file" jsonschema:"Patch file name, as in .fork.yaml"`
	Link string `json:"link" jsonschema:"Upstream pull request or issue URL"`
}
type RetireIn struct {
	Name    string `json:"name" jsonschema:"Fork repository name"`
	Archive bool   `json:"archive,omitempty" jsonschema:"Archive it now. Only after what uses it points back at upstream, and only when the user asked"`
}
type Empty struct{}
type TextOut struct {
	Text string `json:"text"`
}
type ListOut struct {
	Forks []Fork `json:"forks"`
}

func text(t string, err error) (*mcp.CallToolResult, TextOut, error) { return nil, TextOut{t}, err }

// NewMCP builds the tool set.
func NewMCP(s *Service, version string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fork-keeper", Version: version}, &mcp.ServerOptions{Instructions: instructions})
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(srv, &mcp.Tool{Name: "guide", Description: "The manual: how forks are kept, how to add or change a patch, and what happens on a conflict. Read it before changing anything.", Annotations: ro},
		func(context.Context, *mcp.CallToolRequest, Empty) (*mcp.CallToolResult, TextOut, error) {
			return text(skill.Text, nil)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_forks", Description: "Every managed fork: upstream, why it exists, latest release, the upstream version it is built on, last sync run, open problems and what uses it.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ Empty) (*mcp.CallToolResult, ListOut, error) {
			l, err := s.List(ctx)
			return nil, ListOut{l}, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "explain_fork", Description: "One fork in full: .fork.yaml, each patch with why it exists and where its upstream pull request stands, upstream's newest release, and open problems.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in NameIn) (*mcp.CallToolResult, *Detail, error) {
			d, err := s.Explain(ctx, in.Name)
			return nil, d, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "sync_fork", Description: "Run a fork's sync now instead of waiting for the daily run: rebuild on upstream's newest version and release if anything changed."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in NameIn) (*mcp.CallToolResult, TextOut, error) {
			return text(s.Sync(ctx, in.Name))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "create_fork", Description: "Fork an upstream project into the organization and set it up as a managed fork: recipe branch, sync workflow, topic and branch rules. Use this whenever a fork is needed, so it is never forgotten. Then make the change on a branch of the fork and call add_patch."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in CreateIn) (*mcp.CallToolResult, TextOut, error) {
			return text(s.Create(ctx, in))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "adopt_fork", Description: "Bring a repository that already has a recipe on joict in line: default branch, topic, Actions and branch rules. Safe to repeat."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in AdoptIn) (*mcp.CallToolResult, TextOut, error) {
			err := s.Adopt(ctx, in.Name, in.Builds)
			return text("adopted "+in.Name, err)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "add_patch", Description: "Turn a branch of the fork into a patch: opens a pull request to joict that adds the patch file, records it in .fork.yaml and bumps the patch level. Its check builds it; merging releases it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in AddPatchIn) (*mcp.CallToolResult, TextOut, error) {
			return text(s.AddPatch(ctx, in))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "upstream_pr_link", Description: "How to open a pull request upstream from a branch of the fork. The user's own gh opens it: the server cannot write upstream.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in LinkIn) (*mcp.CallToolResult, TextOut, error) {
			return text(s.UpstreamPRLink(ctx, in.Fork, in.Branch))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "record_upstream", Description: "Link a patch to its upstream pull request or issue (as a pull request to joict). fork-keeper then alerts when upstream merges it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in RecordIn) (*mcp.CallToolResult, TextOut, error) {
			return text(s.RecordUpstream(ctx, in.Fork, in.File, in.Link))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "retire_fork", Description: "Say what must change before a fork can go back to upstream; with archive=true, archive it. Never edits what uses the fork: propose those changes as commits or pull requests in those repositories."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in RetireIn) (*mcp.CallToolResult, TextOut, error) {
			return text(s.Retire(ctx, in.Name, in.Archive))
		})

	srv.AddResource(&mcp.Resource{URI: "skill://fork-keeper/SKILL.md", Name: "fork-keeper skill", MIMEType: "text/markdown", Description: "How to use fork-keeper"},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "skill://fork-keeper/SKILL.md", MIMEType: "text/markdown", Text: skill.Text}}}, nil
		})
	return srv
}
