package keeper

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jorisdejosselin/fork-keeper/templates"
)

func TestCreateSetsUpARecipeFork(t *testing.T) {
	s, f, _, _ := setup(t, map[string]string{
		"POST /repos/up/tool/forks":                      `{"name":"tool","full_name":"joict-forks/tool","html_url":"https://github.com/joict-forks/tool","default_branch":"main"}`,
		"GET /repos/joict-forks/tool/git/ref/heads/main": `{}`,
		"POST /repos/joict-forks/tool/git/blobs":         `{"sha":"blob"}`,
		"POST /repos/joict-forks/tool/git/trees":         `{"sha":"tree"}`,
		"POST /repos/joict-forks/tool/git/commits":       `{"sha":"c1"}`,
		"GET /repos/joict-forks/tool/rulesets":           `[{"id":4,"name":"fork-keeper: keep joict history"}]`,
	})
	s.WorkflowRef, s.WorkflowTemplate = "v1.2.3", templates.Workflow
	msg, err := s.Create(context.Background(), CreateIn{Upstream: "up/tool", Why: "needs X", Image: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "https://github.com/joict-forks/tool") {
		t.Error(msg)
	}
	if w := f.wrote("POST /repos/up/tool/forks"); len(w) != 1 || !strings.Contains(w[0], `"organization":"joict-forks"`) {
		t.Errorf("fork: %q", w)
	}
	if w := f.wrote("POST /repos/joict-forks/tool/git/blobs"); len(w) != 4 {
		t.Errorf("want 4 files (spec, workflow, patch-level, patches/.gitkeep), got %d", len(w))
	}
	if w := f.wrote("POST /repos/joict-forks/tool/git/commits"); len(w) != 1 || !strings.Contains(w[0], `"parents":[]`) {
		t.Errorf("recipe commit must start without history: %q", w)
	}
	if w := f.wrote("POST /repos/joict-forks/tool/git/refs"); len(w) != 1 || !strings.Contains(w[0], `"refs/heads/joict"`) {
		t.Errorf("ref: %q", w)
	}
	if w := f.wrote("PATCH /repos/joict-forks/tool "); len(w) != 1 || !strings.Contains(w[0], `"default_branch":"joict"`) {
		t.Errorf("default branch: %q", w)
	}
	if w := f.wrote("PUT /repos/joict-forks/tool/topics"); len(w) != 1 || !strings.Contains(w[0], Topic) {
		t.Errorf("topic: %q", w)
	}
	// The ruleset exists already, so it is updated, not created again.
	if w := f.wrote("PUT /repos/joict-forks/tool/rulesets/4"); len(w) != 1 || !strings.Contains(w[0], "non_fast_forward") {
		t.Errorf("ruleset update: %q", w)
	}
	if w := f.wrote("POST /repos/joict-forks/tool/rulesets"); len(w) != 0 {
		t.Errorf("ruleset created twice: %q", w)
	}
}

func TestRecipeWorkflowIsPinned(t *testing.T) {
	s := &Service{WorkflowRef: "v1.2.3", WorkflowTemplate: templates.Workflow}
	files, err := s.recipe("tool", &Spec{Upstream: "a/b", Why: "x", Follow: "release"})
	if err != nil {
		t.Fatal(err)
	}
	wf := files[".github/workflows/fork-keeper.yml"]
	if !strings.Contains(wf, "sync.yml@v1.2.3") || strings.Contains(wf, "CRON") || !strings.Contains(wf, `cron: "`+cron("tool")+`"`) {
		t.Fatal(wf)
	}
	none, _ := s.recipe("tool", &Spec{Upstream: "a/b", Why: "x", Follow: "none"})
	if len(none) != 1 {
		t.Fatalf("a PR-only fork gets only .fork.yaml: %v", none)
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	s, _, _, _ := setup(t, nil)
	for _, in := range []CreateIn{{Upstream: "x", Why: "y"}, {Upstream: "a/b"}, {Upstream: "a/b", Why: "y", Follow: "none"}} {
		if _, err := s.Create(context.Background(), in); err == nil {
			t.Errorf("expected an error for %+v", in)
		}
	}
}

func TestMCPNeedsToken(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "TOKEN_JORIS"), []byte(strings.Repeat("a", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokens, err := LoadTokens(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Handler(&Service{}, tokens, "test"))
	defer srv.Close()
	for tok, want := range map[string]int{"": 401, "wrong": 401, strings.Repeat("a", 40): 200} {
		req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("token %q: %d, want %d", tok, res.StatusCode, want)
		}
	}
	if _, err := LoadTokens(t.TempDir()); err == nil {
		t.Error("an empty token dir must fail")
	}
}
