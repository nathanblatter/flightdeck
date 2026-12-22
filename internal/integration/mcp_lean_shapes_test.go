package integration

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flightdeck/internal/mcp"
	"flightdeck/internal/store"
)

// The response of an MCP tool is a contract other agents read. These tests pin
// the exact JSON (uuids and timestamps normalized) of every tool whose default
// shape flightdeck-119 and flightdeck-122 changed:
//
//   - testdata/mcp_shapes/compact_*.json: the default reply.
//   - testdata/mcp_shapes/full_*.json: the verbosity=full reply. These files
//     were generated from origin/main (adaa69d) BEFORE the change, from the
//     tools' then-default replies, so they prove verbosity=full still returns
//     what agents used to get. Do not regenerate them from this branch.
//
// FD_UPDATE_GOLDEN=compact rewrites the compact files after an intended change.

type shapeCall struct {
	name string
	tool string
	args map[string]any
}

// shapeCalls is one fixed sequence against a fresh fixture, so refs, versions
// and counts are the same on every run.
func shapeCalls() []shapeCall {
	crit := []map[string]any{{"text": "widget passes the bench test", "done": true}, {"text": "calibration sheet filed"}}
	return []shapeCall{
		{"list_items", "list_items", map[string]any{"project": "gold"}},
		{"search_project", "search", map[string]any{"query": "widget", "project": "gold"}},
		{"search_all", "search", map[string]any{"query": "widget"}},
		{"create_item", "create_item", map[string]any{
			"project": "gold", "title": "order replacement widget", "body": "The spare is out of stock; order two.",
			"type": "task", "priority": "high", "tags": []string{"parts"}, "due_at": "2027-03-01", "recur": "p6m",
			"acceptance_criteria": crit,
		}},
		{"create_items", "create_items", map[string]any{"items": []map[string]any{
			{"project": "gold", "title": "first of a batch", "body": "one"},
			{"project": "gold", "title": "second of a batch", "type": "bug", "acceptance_criteria": crit},
		}}},
		{"update_item", "update_item", map[string]any{"id": "gold-1", "status": "in_progress", "priority": "urgent"}},
		{"log_activity_item", "log_activity", map[string]any{
			"project": "gold", "item": "gold-1", "kind": "decision", "confidence": "confirmed",
			"body": "Chose the brass widget: the steel one failed the bench test twice.",
		}},
		{"log_activity_project", "log_activity", map[string]any{"project": "gold", "kind": "progress", "body": "Bench rebuilt."}},
		{"complete_item_recurring", "complete_item", map[string]any{"item": "gold-2", "why": "Rotated at 72,900 miles."}},
		{"complete_item_plain", "complete_item", map[string]any{"item": "gold-1", "why": "Calibrated and filed."}},
	}
}

// seedShapeFixture builds project "gold": gold-1 (long body, checklist, tags,
// due date), gold-2 (recurring on a free-text rule), and one note on gold-1.
func seedShapeFixture(t *testing.T) (url string) {
	t.Helper()
	st, svc := setup(t)
	p := mkProject(t, st, "gold")
	body := "Calibrate the golden widget on the bench. " + strings.Repeat("Each pass tightens the tolerance a little further. ", 8)
	typ, prio := "bug", "high"
	due := time.Date(2027, 1, 15, 23, 59, 59, 0, time.UTC)
	it := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Type: &typ, Priority: &prio, Title: "golden widget calibration", Body: &body,
		Tags: []string{"bench", "widget"}, DueAt: &due,
		AcceptanceCriteria: json.RawMessage(`[{"text":"tolerance under 0.1 mm","done":true},{"text":"sheet signed","done":false},{"text":"photo attached","done":false}]`),
	}, "tester")
	rule := "at the next oil change"
	mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "rotate the tires", Recur: &rule}, "tester")
	kind, actor, note := "decision", "tester", "Widget decision: calibrate before every run, because drift doubled last month."
	if _, err := svc.LogActivity(t.Context(), store.CreateActivityParams{
		ProjectID: p.ID, ItemID: store.PgUUID(it.ID), Kind: &kind, Actor: &actor, Body: &note,
	}); err != nil {
		t.Fatalf("seed note: %v", err)
	}
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	t.Cleanup(srv.Close)
	return srv.URL
}

func goldenPath(name string) string {
	return filepath.Join("testdata", "mcp_shapes", name+".json")
}

func checkGolden(t *testing.T, name, got string, update bool) {
	t.Helper()
	got = normalizeJSON(got) + "\n"
	if update {
		if err := os.WriteFile(goldenPath(name), []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenPath(name))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if got != string(want) {
		t.Errorf("%s changed shape.\n got: %s\nwant: %s", name, got, want)
	}
}

// The default reply of every changed tool, byte for byte.
func TestMCPCompactShapesGolden(t *testing.T) {
	url := seedShapeFixture(t)
	update := os.Getenv("FD_UPDATE_GOLDEN") == "compact"
	for _, c := range shapeCalls() {
		checkGolden(t, "compact_"+c.name, toolText(t, callTool(t, url, c.tool, c.args)), update)
	}
	// list_items' titles-only verbosity (new; no pre-change counterpart).
	checkGolden(t, "brief_list_items",
		toolText(t, callTool(t, url, "list_items", map[string]any{"project": "gold", "verbosity": "brief"})), update)
}

// verbosity=full returns what each tool returned before the change: the files
// were written from origin/main, where list_items/search took verbosity=full
// and the write tools had no verbosity at all (their only reply was the whole
// record).
func TestMCPFullShapesUnchanged(t *testing.T) {
	url := seedShapeFixture(t)
	for _, c := range shapeCalls() {
		c.args["verbosity"] = "full"
		checkGolden(t, "full_"+c.name, toolText(t, callTool(t, url, c.tool, c.args)), false)
	}
}
