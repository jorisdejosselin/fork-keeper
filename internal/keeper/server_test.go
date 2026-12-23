package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK checks every answer against the schema it derives from the Go type,
// so these calls go through a real MCP session.
func TestReadToolsAnswerThroughMCP(t *testing.T) {
	s, _, _, _ := setup(t, map[string]string{
		"GET /repos/joict-forks/plextraktsync":  `{"name":"plextraktsync","full_name":"joict-forks/plextraktsync","topics":["joict-fork"]}`,
		"GET /repos/joict-forks/renpho-escs20m": `{"name":"renpho-escs20m","full_name":"joict-forks/renpho-escs20m","topics":["joict-fork"]}`,
	})
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv, err := NewMCP(s, "test").Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		res, err := c.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s %v: %v", tool, args, err)
		}
		b, _ := json.Marshal(res)
		if res.IsError {
			t.Fatalf("%s %v: %s", tool, args, b)
		}
		out, ok := res.StructuredContent.(map[string]any)
		if !ok {
			t.Fatalf("%s %v: no structured content: %s", tool, args, b)
		}
		return out
	}

	if forks, _ := call("list_forks", nil)["forks"].([]any); len(forks) != 2 {
		t.Errorf("list_forks: %v", forks)
	}
	d := call("explain_fork", map[string]any{"name": "plextraktsync"})
	list, _ := d["patch_list"].([]any)
	if fmt.Sprint(d["patches"]) != "1" || len(list) != 1 {
		t.Fatalf("explain_fork: %v", d)
	}
	if p, _ := list[0].(map[string]any); p["file"] != "0001-a.patch" || p["upstream_state"] != "merged" {
		t.Errorf("patch: %v", p)
	}
	call("explain_fork", map[string]any{"name": "renpho-escs20m"})
}
