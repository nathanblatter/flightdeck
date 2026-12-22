package integration

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"flightdeck/internal/mcp"
)

// Byte budgets on the payload fixture (lean_fixture_test.go). Measured on that
// fixture at origin/main adaa69d, before flightdeck-119/122:
//
//	list_items(project)        54,516
//	search(unscoped)           43,438
//	search(project)            43,438
//	create_item                 3,823
//	update_item(status)         1,714
//	log_activity                1,446
//
// The budgets below are the items' acceptance criteria where they give one,
// otherwise a little above what the lean shapes measure, so a field creeping
// back into a default reply fails here.
func TestMCPLeanPayloadBudgets(t *testing.T) {
	st, svc := setup(t)
	seedPayloadFixture(t, st, svc)
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()

	size := func(tool string, args map[string]any) int {
		t.Helper()
		return len(toolText(t, callTool(t, srv.URL, tool, args)))
	}
	budget := func(what string, got, max int) {
		t.Helper()
		t.Logf("%-28s %6d bytes (budget %d)", what, got, max)
		if got > max {
			t.Errorf("%s is %d bytes, budget %d", what, got, max)
		}
	}

	budget("list_items(project)", size("list_items", map[string]any{"project": "fx"}), 30000)
	budget("list_items(brief)", size("list_items", map[string]any{"project": "fx", "verbosity": "brief"}), 12000)
	budget("search(unscoped)", size("search", map[string]any{"query": fixtureQuery}), 37500)
	budget("search(project)", size("search", map[string]any{"query": fixtureQuery, "project": "fx"}), 35000)

	body := strings.Repeat("Perf audit: measured evidence, expected gain, risk and the suggested change, written out in full. ", 30)
	budget("create_item", size("create_item", map[string]any{
		"project": "fx", "title": "Write tools echo the whole record back: about 970 KB a week of text the agent just sent",
		"body": body, "tags": []string{"perf-audit-2026-12", "mcp", "token-economy"}, "due_at": "2027-02-01",
		"acceptance_criteria": []map[string]any{{"text": "Before: baseline recorded"}, {"text": "After: 300 bytes or less"}},
	}), 300)
	budget("update_item(status)", size("update_item", map[string]any{"id": "fx-1", "status": "in_progress"}), 300)
	budget("complete_item", size("complete_item", map[string]any{"item": "fx-2", "why": body}), 300)
	budget("log_activity", size("log_activity", map[string]any{"project": "fx", "item": "fx-1", "kind": "decision", "body": body}), 300)
}

// A lean row must still be enough to act on: its ref opens the whole item
// (uuid, version, checklist text), and the version from a write
// acknowledgement works as the optimistic lock of the next write.
func TestMCPLeanRowsAreActionable(t *testing.T) {
	url := seedShapeFixture(t)

	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(toolText(t, callTool(t, url, "list_items", map[string]any{"project": "gold"}))), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("list_items returned %d rows, want 2", len(page.Items))
	}
	for _, row := range page.Items {
		// The fixture's items were filed by hand, and a lean row says so
		// (only source=agent is left implicit): intake triage reads lists.
		if row["source"] != "manual" {
			t.Errorf("lean row %v: source = %v, want manual", row["ref"], row["source"])
		}
		for _, gone := range []string{"id", "project_id", "position", "created_at", "version", "acceptance_criteria"} {
			if _, ok := row[gone]; ok {
				t.Errorf("lean row %v still carries %q", row["ref"], gone)
			}
		}
		var full struct {
			ID, Ref            string
			Version            int
			AcceptanceCriteria []map[string]any `json:"acceptance_criteria"`
		}
		if err := json.Unmarshal([]byte(toolText(t, callTool(t, url, "get_item", map[string]any{"id": row["ref"]}))), &full); err != nil {
			t.Fatal(err)
		}
		if full.ID == "" || full.Ref != row["ref"] || full.Version == 0 {
			t.Fatalf("get_item(%v) did not return the whole item: %+v", row["ref"], full)
		}
		if total, _ := row["acceptance_total"].(float64); int(total) != len(full.AcceptanceCriteria) {
			t.Errorf("%v: acceptance_total %v, but get_item has %d criteria", row["ref"], row["acceptance_total"], len(full.AcceptanceCriteria))
		}
	}

	// ack.version is the version to pass back; a stale one is still a conflict.
	var ack struct {
		ID, Ref string
		Version int
	}
	if err := json.Unmarshal([]byte(toolText(t, callTool(t, url, "update_item", map[string]any{"id": "gold-1", "priority": "low"}))), &ack); err != nil {
		t.Fatal(err)
	}
	if ack.ID == "" || ack.Ref != "gold-1" || ack.Version != 2 {
		t.Fatalf("update_item ack = %+v, want id, ref gold-1, version 2", ack)
	}
	callTool(t, url, "update_item", map[string]any{"id": ack.ID, "status": "todo", "expected_version": ack.Version})

	// An item an agent files over MCP has source=agent, which a lean row
	// leaves out.
	callTool(t, url, "create_item", map[string]any{"project": "gold", "title": "filed by an agent"})
	if rows := toolText(t, callTool(t, url, "list_items", map[string]any{"project": "gold"})); strings.Contains(rows, `"source":"agent"`) || strings.Count(rows, `"source":"manual"`) != 2 {
		t.Errorf("lean rows should name only non-agent sources: %s", rows)
	}

	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: url}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sess.Close()
	res, err := sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: "update_item", Arguments: map[string]any{"id": "gold-1", "status": "done", "expected_version": ack.Version}})
	if err == nil && !res.IsError {
		t.Fatal("update_item with a stale expected_version must be rejected")
	}

	// Tools that do not know verbosity=brief treat it as compact, not an error.
	if got := toolText(t, callTool(t, url, "search", map[string]any{"query": "widget", "project": "gold", "verbosity": "brief"})); !strings.Contains(got, `"body"`) {
		t.Fatalf("search with verbosity=brief should fall back to compact rows: %s", got)
	}

	// The manifest says what it does: verbosity is an argument of every write
	// tool (once per call, not per create_items element), and each changed
	// tool's description names its default reply and the way to the full one.
	tools, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	wantWords := map[string][]string{
		"create_item":   {"acknowledgement", "verbosity=full", "version"},
		"create_items":  {"acknowledgement", "verbosity=full", "input order"},
		"update_item":   {"acknowledgement", "verbosity=full", "spawned", "nudges", "acceptance_total"},
		"complete_item": {"acknowledgement", "verbosity=full", "spawned", "nudges"},
		"log_activity":  {"acknowledgement", "verbosity=full"},
		"list_items":    {"verbosity=brief", "verbosity=full", "acceptance_total", "get_item"},
		"search":        {"verbosity=full", "acceptance_total", "get_item", "item_id"},
	}
	seen := 0
	for _, tool := range tools.Tools {
		words, ok := wantWords[tool.Name]
		if !ok {
			continue
		}
		seen++
		for _, w := range words {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s description does not mention %q", tool.Name, w)
			}
		}
		schema, _ := json.Marshal(tool.InputSchema)
		var s struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(schema, &s); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.Properties["verbosity"]; !ok {
			t.Errorf("%s input schema has no verbosity property: %s", tool.Name, schema)
		}
		if tool.Name == "create_items" && strings.Count(string(schema), `"verbosity"`) != 1 {
			t.Errorf("create_items should take verbosity once, not per item: %s", schema)
		}
		if tool.Name == "update_item" {
			for _, p := range []string{"id", "status", "expected_version", "acceptance_criteria"} {
				if _, ok := s.Properties[p]; !ok {
					t.Errorf("update_item lost its %q argument: %s", p, schema)
				}
			}
		}
	}
	if seen != len(wantWords) {
		t.Fatalf("found %d of %d changed tools in the manifest", seen, len(wantWords))
	}
}
