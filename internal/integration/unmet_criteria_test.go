package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"flightdeck/internal/api"
	"flightdeck/internal/mcp"
	"flightdeck/internal/service"
	"flightdeck/internal/store"
)

// flightdeck-128: moving an item into done while an acceptance criterion is
// unmet is refused on every path (update_item, complete_item, create with
// status=done, REST PATCH and POST), checked on the row as written so one call
// can tick the last criterion and close. wontfix, items with no criteria and
// edits to items already done are not affected.

func criteria(cs ...any) json.RawMessage {
	type c struct {
		Text string `json:"text"`
		Done bool   `json:"done"`
	}
	var out []c
	for i := 0; i+1 < len(cs); i += 2 {
		out = append(out, c{Text: cs[i].(string), Done: cs[i+1].(bool)})
	}
	b, _ := json.Marshal(out)
	return b
}

// itemState reads back status plus the side effects a close writes.
func itemState(t *testing.T, st *store.Store, id any) (status string, statusChanges, decisions int) {
	t.Helper()
	if err := st.Pool.QueryRow(context.Background(), `SELECT status FROM items WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatalf("status: %v", err)
	}
	statusChanges = countRows(t, st, `SELECT count(*) FROM activity WHERE item_id=$1 AND kind='status_change'`, id)
	decisions = countRows(t, st, `SELECT count(*) FROM activity WHERE item_id=$1 AND kind='decision'`, id)
	return
}

func TestCloseRefusedWithUnmetCriteriaService(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Title: "contract", Status: ptr("in_progress"),
		AcceptanceCriteria: criteria("tests pass", true, "CI green", false, "docs updated", false),
	}, "t")

	// update_item(status=done) is refused and names what is missing.
	_, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: it.ID, Status: ptr("done"), Body: ptr("edited")}, "t")
	var ue *service.UnmetCriteriaError
	if !errors.Is(err, service.ErrUnmetCriteria) || !errors.As(err, &ue) {
		t.Fatalf("update to done: err = %v, want ErrUnmetCriteria", err)
	}
	if ue.Ref != "alpha-1" || ue.Total != 3 || len(ue.Unmet) != 2 || ue.Unmet[0] != "CI green" || ue.Unmet[1] != "docs updated" {
		t.Fatalf("unexpected refusal detail: %+v", ue)
	}
	// complete_item is refused too.
	if _, err := svc.CompleteItem(ctx, it.ID, "shipped", "new summary", "t"); !errors.Is(err, service.ErrUnmetCriteria) {
		t.Fatalf("complete: err = %v, want ErrUnmetCriteria", err)
	}
	// Nothing was written by either refusal: not the status, the body edit
	// that rode along, the decision, a status_change or the summary.
	status, changes, decisions := itemState(t, st, it.ID)
	if status != "in_progress" || changes != 0 || decisions != 0 {
		t.Fatalf("refused close wrote: status=%s status_changes=%d decisions=%d", status, changes, decisions)
	}
	got, _ := st.GetItem(ctx, it.ID)
	if got.Body != "" {
		t.Fatalf("refused update kept its body edit: %q", got.Body)
	}
	proj, _ := st.GetProjectBySlug(ctx, "alpha")
	if proj.Summary == "new summary" {
		t.Fatal("refused complete changed the project summary")
	}

	// wontfix is not done: always allowed.
	other := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Title: "abandoned", AcceptanceCriteria: criteria("never", false),
	}, "t")
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: other.ID, Status: ptr("wontfix")}, "t"); err != nil {
		t.Fatalf("wontfix refused: %v", err)
	}

	// One call that ticks the last criteria and sets done passes.
	w, err := svc.UpdateItemResult(ctx, store.UpdateItemParams{
		ID: it.ID, Status: ptr("done"),
		AcceptanceCriteria: criteria("tests pass", true, "CI green", true, "docs updated", true),
	}, "t")
	if err != nil {
		t.Fatalf("tick-and-close in one call: %v", err)
	}
	if w.Item.Status != "done" {
		t.Fatalf("status = %s, want done", w.Item.Status)
	}
	if _, changes, _ := itemState(t, st, it.ID); changes != 1 {
		t.Fatalf("status_change rows = %d, want 1", changes)
	}
}

func TestCloseWithoutCriteriaUnchanged(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	a := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "no checklist"}, "t")
	b := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "empty checklist", AcceptanceCriteria: json.RawMessage(`[]`)}, "t")
	if _, err := svc.CompleteItem(ctx, a.ID, "done", "", "t"); err != nil {
		t.Fatalf("complete without criteria: %v", err)
	}
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: b.ID, Status: ptr("done")}, "t"); err != nil {
		t.Fatalf("update with empty criteria: %v", err)
	}
	c := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "all met", AcceptanceCriteria: criteria("x", true)}, "t")
	if _, err := svc.CompleteItem(ctx, c.ID, "done", "", "t"); err != nil {
		t.Fatalf("complete with every criterion met: %v", err)
	}
}

// Items closed before the rule (or closed and then unticked) stay editable:
// the rule guards the transition into done, not the done state.
func TestAlreadyDoneItemStillEditable(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "legacy", AcceptanceCriteria: criteria("owed", false)}, "t")
	// Simulate a pre-rule close: write the row directly, as the 103 legacy
	// done items with unmet criteria were.
	if _, err := st.Pool.Exec(ctx, `UPDATE items SET status='done', closed_at=now() WHERE id=$1`, it.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: it.ID, Body: ptr("a note added later"), Tags: []string{"x"}}, "t"); err != nil {
		t.Fatalf("editing an already-done item: %v", err)
	}
	// Re-sending status=done on a done item is not a transition either.
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: it.ID, Status: ptr("done"), Priority: ptr("low")}, "t"); err != nil {
		t.Fatalf("done -> done re-update: %v", err)
	}
	// complete_item retried on it succeeds (no transition, nothing to refuse).
	if _, err := svc.CompleteItem(ctx, it.ID, "retry", "", "t"); err != nil {
		t.Fatalf("complete on already-done item: %v", err)
	}
	// Reopening and closing again goes through the rule.
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: it.ID, Status: ptr("todo")}, "t"); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: it.ID, Status: ptr("done")}, "t"); !errors.Is(err, service.ErrUnmetCriteria) {
		t.Fatalf("re-close after reopen: err = %v, want ErrUnmetCriteria", err)
	}
}

// A refused close of a recurring item spawns no successor.
func TestRefusedRecurringCloseSpawnsNothing(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "life")
	it := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Title: "oil change", Recur: ptr("P6M"), AcceptanceCriteria: criteria("receipt filed", false),
	}, "t")
	if _, err := svc.CompleteItemResult(ctx, it.ID, "changed", "", "t"); !errors.Is(err, service.ErrUnmetCriteria) {
		t.Fatalf("complete: err = %v, want ErrUnmetCriteria", err)
	}
	if _, err := svc.UpdateItemResult(ctx, store.UpdateItemParams{ID: it.ID, Status: ptr("done")}, "t"); !errors.Is(err, service.ErrUnmetCriteria) {
		t.Fatalf("update: err = %v, want ErrUnmetCriteria", err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM items`); n != 1 {
		t.Fatalf("items = %d after refused closes, want 1 (no successor)", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_links`); n != 0 {
		t.Fatalf("item_links = %d, want 0", n)
	}
}

// Creating an item straight into done is a transition into done; a batch with
// one such item rolls back whole, like any other failed batch item.
func TestCreateDoneWithUnmetCriteriaRefused(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	if _, err := svc.CreateItem(ctx, store.CreateItemParams{
		ProjectID: p.ID, Title: "born done", Status: ptr("done"), AcceptanceCriteria: criteria("owed", false),
	}, "t"); !errors.Is(err, service.ErrUnmetCriteria) {
		t.Fatalf("create done: err = %v, want ErrUnmetCriteria", err)
	}
	_, err := svc.BulkCreateItems(ctx, []store.CreateItemParams{
		{ProjectID: p.ID, Title: "fine"},
		{ProjectID: p.ID, Title: "born done", Status: ptr("done"), AcceptanceCriteria: criteria("owed", false)},
	}, "t")
	if !errors.Is(err, service.ErrUnmetCriteria) {
		t.Fatalf("bulk create: err = %v, want ErrUnmetCriteria", err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM items`); n != 0 {
		t.Fatalf("items = %d, want 0", n)
	}
	// Done with every criterion met, or wontfix with unmet ones, is fine.
	if _, err := svc.CreateItem(ctx, store.CreateItemParams{
		ProjectID: p.ID, Title: "met", Status: ptr("done"), AcceptanceCriteria: criteria("x", true),
	}, "t"); err != nil {
		t.Fatalf("create done with criteria met: %v", err)
	}
	if _, err := svc.CreateItem(ctx, store.CreateItemParams{
		ProjectID: p.ID, Title: "dropped", Status: ptr("wontfix"), AcceptanceCriteria: criteria("x", false),
	}, "t"); err != nil {
		t.Fatalf("create wontfix: %v", err)
	}
}

// mcpErrText calls a tool that must fail and returns the error text the agent
// sees.
func mcpErrText(t *testing.T, url, tool string, args map[string]any) string {
	t.Helper()
	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: url}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sess.Close()
	res, err := sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	if !res.IsError {
		t.Fatalf("%s succeeded, want a tool error", tool)
	}
	return res.Content[0].(*mcpsdk.TextContent).Text
}

func TestCloseRefusedWithUnmetCriteriaMCP(t *testing.T) {
	st, svc := setup(t)
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Title: "contract", AcceptanceCriteria: criteria("tests pass", true, "CI green", false),
	}, "t")
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()

	want := `cannot mark alpha-1 done: 1 of 2 acceptance criteria unmet: "CI green". ` +
		`Tick each one done in acceptance_criteria (the same update may also set status=done), or set status=wontfix if it will not be done.`
	if got := mcpErrText(t, srv.URL, "complete_item", map[string]any{"item": "alpha-1", "why": "shipped"}); got != want {
		t.Fatalf("complete_item error:\n got %q\nwant %q", got, want)
	}
	if got := mcpErrText(t, srv.URL, "update_item", map[string]any{"id": "alpha-1", "status": "done"}); got != want {
		t.Fatalf("update_item error:\n got %q\nwant %q", got, want)
	}
	if got := mcpErrText(t, srv.URL, "create_item", map[string]any{
		"project": "alpha", "title": "born done", "status": "done",
		"acceptance_criteria": []map[string]any{{"text": "owed"}},
	}); !strings.Contains(got, `acceptance criteria unmet: "owed"`) {
		t.Fatalf("create_item error: %q", got)
	}
	if status, changes, decisions := itemState(t, st, it.ID); status != "backlog" || changes != 0 || decisions != 0 {
		t.Fatalf("refused MCP close wrote: status=%s status_changes=%d decisions=%d", status, changes, decisions)
	}

	// Tick the last criterion and close in the same update_item call.
	callTool(t, srv.URL, "update_item", map[string]any{
		"id": "alpha-1", "status": "done",
		"acceptance_criteria": []map[string]any{{"text": "tests pass", "done": true}, {"text": "CI green", "done": true}},
	})
	if status, changes, _ := itemState(t, st, it.ID); status != "done" || changes != 1 {
		t.Fatalf("after tick-and-close: status=%s status_changes=%d", status, changes)
	}

	// complete_item on an item with every criterion met closes it.
	met := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "met", AcceptanceCriteria: criteria("x", true)}, "t")
	callTool(t, srv.URL, "complete_item", map[string]any{"item": met.Ref, "why": "all met"})
	if status, _, decisions := itemState(t, st, met.ID); status != "done" || decisions != 1 {
		t.Fatalf("complete_item with met criteria: status=%s decisions=%d", status, decisions)
	}
}

func TestCloseRefusedWithUnmetCriteriaREST(t *testing.T) {
	st, svc := setup(t)
	key := writeKey(t, st)
	mux := http.NewServeMux()
	mux.Handle("/api/", api.New(st, svc).Routes())
	ts := httptest.NewServer(mux)
	defer ts.Close()
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Title: "contract", AcceptanceCriteria: criteria("CI green", false),
	}, "t")
	url := ts.URL + "/api/items/" + it.ID.String()

	resp, body := doJSON(t, http.MethodPatch, url, key, map[string]any{"status": "done"}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("PATCH done: %d %s, want 409", resp.StatusCode, body)
	}
	if msg := errorMsg(body); !strings.HasPrefix(msg, `cannot mark alpha-1 done: 1 of 1 acceptance criteria unmet: "CI green".`) {
		t.Fatalf("PATCH error message: %q", msg)
	}
	resp, body = doJSON(t, http.MethodPost, ts.URL+"/api/items", key, map[string]any{
		"project": "alpha", "title": "born done", "status": "done",
		"acceptance_criteria": []map[string]any{{"text": "owed", "done": false}},
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("POST done: %d %s, want 409", resp.StatusCode, body)
	}
	// wontfix passes; a later PATCH that ticks and closes passes.
	other := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "x", AcceptanceCriteria: criteria("y", false)}, "t")
	if resp, body := doJSON(t, http.MethodPatch, ts.URL+"/api/items/"+other.ID.String(), key, map[string]any{"status": "wontfix"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH wontfix: %d %s", resp.StatusCode, body)
	}
	resp, body = doJSON(t, http.MethodPatch, url, key, map[string]any{
		"status": "done", "acceptance_criteria": []map[string]any{{"text": "CI green", "done": true}},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH tick-and-close: %d %s", resp.StatusCode, body)
	}
}
