package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"flightdeck/internal/auth"
	"flightdeck/internal/mcp"
	"flightdeck/internal/store"
)

// These tests pin the request handling that the REST handlers and the MCP
// tools share through helpers (project filter, delete-by-id, item detail,
// due_at keep/clear/replace, create-item params). They were written against
// the code before the helpers existed and pass unchanged on both sides, which
// is the evidence that pulling the logic together changed no behaviour.

func writeKey(t *testing.T, st *store.Store) string {
	t.Helper()
	return mkKey(t, st, "parity-write", []string{auth.ScopeRead, auth.ScopeWrite}, nil)
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

func toolJSON[T any](t *testing.T, res *mcpsdk.CallToolResult) T {
	t.Helper()
	text, ok := res.Content[0].(*mcpsdk.TextContent)
	if !ok {
		t.Fatalf("first content block is %T, want text", res.Content[0])
	}
	return decode[T](t, []byte(text.Text))
}

type itemView struct {
	ID        string  `json:"id"`
	Ref       string  `json:"ref"`
	ProjectID string  `json:"project_id"`
	Title     string  `json:"title"`
	Source    string  `json:"source"`
	DueAt     *string `json:"due_at"`
}

func TestRESTProjectFilter(t *testing.T) {
	ts, st, svc, _ := setupHTTP(t)
	key := writeKey(t, st)
	alpha, beta := mkProject(t, st, "alpha"), mkProject(t, st, "beta")
	mkItem(t, svc, store.CreateItemParams{ProjectID: alpha.ID, Title: "alpha widget"}, "t")
	mkItem(t, svc, store.CreateItemParams{ProjectID: beta.ID, Title: "beta widget"}, "t")

	for _, path := range []string{"/api/items", "/api/activity", "/api/search?q=widget"} {
		sep := "?"
		if path == "/api/search?q=widget" {
			sep = "&"
		}
		// By slug and by uuid: only alpha's rows.
		for _, filter := range []string{"project=alpha", "project_id=" + alpha.ID.String()} {
			resp, body := doJSON(t, http.MethodGet, ts.URL+path+sep+filter, key, nil, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s %s: status %d: %s", path, filter, resp.StatusCode, body)
			}
			var rows []map[string]any
			if path == "/api/search?q=widget" {
				rows = decode[struct {
					Items []map[string]any `json:"items"`
				}](t, body).Items
			} else {
				rows = decode[[]map[string]any](t, body)
			}
			if len(rows) != 1 || rows[0]["project_id"] != alpha.ID.String() {
				t.Fatalf("%s %s: want exactly alpha's row, got %s", path, filter, body)
			}
		}
		// project_id wins over project when both are given.
		resp, body := doJSON(t, http.MethodGet, ts.URL+path+sep+"project=beta&project_id="+alpha.ID.String(), key, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s both filters: status %d: %s", path, resp.StatusCode, body)
		}
		resp, body = doJSON(t, http.MethodGet, ts.URL+path+sep+"project_id=nope", key, nil, nil)
		if resp.StatusCode != http.StatusBadRequest || errorMsg(body) != "invalid project_id" {
			t.Fatalf("%s bad project_id: got %d %s", path, resp.StatusCode, body)
		}
		resp, body = doJSON(t, http.MethodGet, ts.URL+path+sep+"project=ghost", key, nil, nil)
		if resp.StatusCode != http.StatusNotFound || errorMsg(body) != "not found" {
			t.Fatalf("%s unknown slug: got %d %s", path, resp.StatusCode, body)
		}
	}
}

func TestRESTDeleteByID(t *testing.T) {
	ts, st, svc, _ := setupHTTP(t)
	key := writeKey(t, st)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	a := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "a"}, "t")
	b := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "b"}, "t")

	// A malformed id is a 400 with the route's own message.
	for path, want := range map[string]string{
		"/api/items/nope":       "invalid id",
		"/api/links/nope":       "invalid id",
		"/api/refs/nope":        "invalid id",
		"/api/webhooks/nope":    "invalid id",
		"/api/attachments/nope": "invalid attachment id",
		"/api/shares/nope":      "invalid share id",
	} {
		resp, body := doJSON(t, http.MethodDelete, ts.URL+path, key, nil, nil)
		if resp.StatusCode != http.StatusBadRequest || errorMsg(body) != want {
			t.Fatalf("DELETE %s: got %d %s, want 400 %q", path, resp.StatusCode, body, want)
		}
	}

	link, err := svc.LinkItems(ctx, a.ID, b.ID, "blocks")
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	ref, err := svc.AddItemRef(ctx, a.ID, "url", "https://example.com", "")
	if err != nil {
		t.Fatalf("ref: %v", err)
	}
	hook, err := st.CreateWebhook(ctx, store.CreateWebhookParams{Url: "https://example.com/hook"})
	if err != nil {
		t.Fatalf("webhook: %v", err)
	}
	for _, path := range []string{
		"/api/links/" + link.ID.String(),
		"/api/refs/" + ref.ID.String(),
		"/api/webhooks/" + hook.ID.String(),
		"/api/items/" + b.ID.String(),
	} {
		resp, body := doJSON(t, http.MethodDelete, ts.URL+path, key, nil, nil)
		if resp.StatusCode != http.StatusNoContent || len(body) != 0 {
			t.Fatalf("DELETE %s: got %d %q, want 204 with no body", path, resp.StatusCode, body)
		}
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_links`); n != 0 {
		t.Fatalf("link rows = %d, want 0", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_refs`); n != 0 {
		t.Fatalf("ref rows = %d, want 0", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhooks`); n != 0 {
		t.Fatalf("webhook rows = %d, want 0", n)
	}
	// Items are soft-deleted: the row stays, marked.
	if n := countRows(t, st, `SELECT count(*) FROM items WHERE id = $1 AND deleted_at IS NOT NULL`, b.ID); n != 1 {
		t.Fatalf("item b not soft-deleted")
	}
	// Deleting an item that does not exist is a 404.
	resp, body := doJSON(t, http.MethodDelete, ts.URL+"/api/items/"+uuid.NewString(), key, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE unknown item: got %d %s, want 404", resp.StatusCode, body)
	}
}

func TestItemDetailAndDueAcrossRESTAndMCP(t *testing.T) {
	ts, st, svc, _ := setupHTTP(t)
	key := writeKey(t, st)
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "dated"}, "t")

	msrv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer msrv.Close()

	// REST GET accepts the uuid and the short ref; MCP get_item returns the
	// same item for both.
	for _, handle := range []string{it.ID.String(), it.Ref} {
		resp, body := doJSON(t, http.MethodGet, ts.URL+"/api/items/"+handle, key, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET item %s: %d %s", handle, resp.StatusCode, body)
		}
		rest := decode[itemView](t, body)
		viaMCP := toolJSON[itemView](t, callTool(t, msrv.URL, "get_item", map[string]any{"id": handle}))
		if rest.ID != it.ID.String() || viaMCP.ID != rest.ID || viaMCP.Ref != rest.Ref {
			t.Fatalf("handle %s: REST %+v vs MCP %+v", handle, rest, viaMCP)
		}
	}
	resp, _ := doJSON(t, http.MethodGet, ts.URL+"/api/items/alpha-999", key, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET unknown ref: got %d, want 404", resp.StatusCode)
	}

	// due_at over REST: a value sets it, absent keeps it, "" clears it, junk is
	// a 400.
	patch := func(body map[string]any) (*http.Response, itemView, []byte) {
		resp, raw := doJSON(t, http.MethodPatch, ts.URL+"/api/items/"+it.ID.String(), key, body, nil)
		var v itemView
		if resp.StatusCode == http.StatusOK {
			v = decode[itemView](t, raw)
		}
		return resp, v, raw
	}
	if resp, v, raw := patch(map[string]any{"due_at": "2026-11-28"}); resp.StatusCode != http.StatusOK || v.DueAt == nil {
		t.Fatalf("PATCH set due: %d %s", resp.StatusCode, raw)
	}
	if resp, v, raw := patch(map[string]any{"title": "dated, renamed"}); resp.StatusCode != http.StatusOK || v.DueAt == nil {
		t.Fatalf("PATCH without due_at must keep it: %d %s", resp.StatusCode, raw)
	}
	if resp, _, raw := patch(map[string]any{"due_at": "next tuesday"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH bad due: %d %s, want 400", resp.StatusCode, raw)
	}
	if resp, v, raw := patch(map[string]any{"due_at": ""}); resp.StatusCode != http.StatusOK || v.DueAt != nil {
		t.Fatalf("PATCH clear due: %d %s", resp.StatusCode, raw)
	}

	// The same three-way rule over MCP update_item.
	if v := toolJSON[itemView](t, callTool(t, msrv.URL, "update_item", map[string]any{"id": it.Ref, "due_at": "2026-12-01T10:00:00Z"})); v.DueAt == nil {
		t.Fatalf("update_item set due: %+v", v)
	}
	if v := toolJSON[itemView](t, callTool(t, msrv.URL, "update_item", map[string]any{"id": it.Ref, "priority": "high"})); v.DueAt == nil {
		t.Fatalf("update_item without due_at must keep it: %+v", v)
	}
	if v := toolJSON[itemView](t, callTool(t, msrv.URL, "update_item", map[string]any{"id": it.Ref, "due_at": ""})); v.DueAt != nil {
		t.Fatalf("update_item clear due: %+v", v)
	}
}

func TestMCPCreateItemAndBatchAgree(t *testing.T) {
	st, svc := setup(t)
	mkProject(t, st, "alpha")
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()

	args := func(title string) map[string]any {
		return map[string]any{
			"project": "alpha", "title": title, "type": "bug", "priority": "high", "status": "todo",
			"body": "", "tags": []string{"x"}, "due_at": "2026-11-28", "recur": "p1y",
			"acceptance_criteria": []map[string]any{{"text": "works"}},
		}
	}
	type created struct {
		Type, Priority, Status, Source, Body string
		Tags                                 []string
		DueAt                                *string `json:"due_at"`
		Recur                                *string
		AcceptanceCriteria                   []map[string]any `json:"acceptance_criteria"`
	}
	// verbosity=full: this test compares the whole stored records (the default
	// reply is an acknowledgement, pinned in mcp_lean_shapes_test.go).
	one := args("one")
	one["verbosity"] = "full"
	single := toolJSON[created](t, callTool(t, srv.URL, "create_item", one))
	batch := toolJSON[struct{ Items []created }](t, callTool(t, srv.URL, "create_items", map[string]any{
		"items": []map[string]any{args("two"), args("three")}, "verbosity": "full",
	}))
	if len(batch.Items) != 2 {
		t.Fatalf("create_items returned %d items, want 2", len(batch.Items))
	}
	for _, c := range append(batch.Items, single) {
		if c.Type != "bug" || c.Priority != "high" || c.Status != "todo" || c.Source != "agent" || c.Body != "" ||
			len(c.Tags) != 1 || c.DueAt == nil || c.Recur == nil || *c.Recur != "P1Y" || len(c.AcceptanceCriteria) != 1 {
			t.Fatalf("created item differs from its input: %+v", c)
		}
	}
	if *single.DueAt != *batch.Items[0].DueAt {
		t.Fatalf("due_at parsed differently: %s vs %s", *single.DueAt, *batch.Items[0].DueAt)
	}

	// Both tools reject the same bad input the same way, before writing.
	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sess.Close()
	errText := func(tool string, a map[string]any) string {
		res, err := sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: tool, Arguments: a})
		if err != nil {
			return err.Error()
		}
		if !res.IsError {
			t.Fatalf("%s accepted bad input %v", tool, a)
		}
		return res.Content[0].(*mcpsdk.TextContent).Text
	}
	for name, mutate := range map[string]func(map[string]any){
		"bad priority": func(a map[string]any) { a["priority"] = "asap" },
		"bad recur":    func(a map[string]any) { a["recur"] = "P0Y" },
		"bad project":  func(a map[string]any) { a["project"] = "ghost" },
		"bad due":      func(a map[string]any) { a["due_at"] = "next tuesday" },
	} {
		bad := args("bad")
		mutate(bad)
		one := errText("create_item", bad)
		many := errText("create_items", map[string]any{"items": []map[string]any{args("ok"), bad}})
		if one != many {
			t.Fatalf("%s: create_item said %q, create_items said %q", name, one, many)
		}
	}
	if n := countRows(t, st, `SELECT count(*) FROM items`); n != 3 {
		t.Fatalf("items = %d, want 3 (a failed batch writes nothing)", n)
	}

	// search and list_items take the same optional project filter.
	if out := toolJSON[struct{ Items []itemView }](t, callTool(t, srv.URL, "list_items", map[string]any{"project": "alpha"})); len(out.Items) != 3 {
		t.Fatalf("list_items project=alpha: %d items, want 3", len(out.Items))
	}
	if out := toolJSON[struct{ Items []itemView }](t, callTool(t, srv.URL, "list_items", map[string]any{"project": ""})); len(out.Items) != 3 {
		t.Fatalf("list_items project=\"\": %d items, want 3 (empty means no filter)", len(out.Items))
	}
	for tool, a := range map[string]map[string]any{
		"list_items": {"project": "ghost"},
		"search":     {"project": "ghost", "query": "one"},
	} {
		if msg := errText(tool, a); msg != `project "ghost" not found` {
			t.Fatalf("%s unknown project: %q", tool, msg)
		}
	}
}

// The stale view's two item lists and next_action render an item identically
// (they share one row conversion): same fields, project slug attached.
func TestStaleAndNextActionRenderItemsAlike(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	due := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	wip := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Title: "wip", Body: ptr("body"), Status: ptr("in_progress"), Priority: ptr("high"),
		Tags: []string{"x"}, DueAt: &due, Recur: ptr("P1W"),
	}, "t")
	bug := mkItem(t, svc, store.CreateItemParams{
		ProjectID: p.ID, Type: ptr("bug"), Title: "bug", Status: ptr("backlog"), Source: ptr("bug_reporter"),
	}, "t")

	cutoff := time.Now().Add(time.Hour)
	stale, err := svc.Stale(ctx, cutoff, cutoff)
	if err != nil {
		t.Fatalf("stale: %v", err)
	}
	next, err := svc.NextAction(ctx, "alpha", 10)
	if err != nil {
		t.Fatalf("next action: %v", err)
	}
	if len(stale.StaleInProgress) != 1 || len(stale.UntriagedBugs) != 1 || len(next.Items) != 2 {
		t.Fatalf("want 1 stale in-progress, 1 untriaged bug, 2 ready; got %d, %d, %d",
			len(stale.StaleInProgress), len(stale.UntriagedBugs), len(next.Items))
	}
	render := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return string(b)
	}
	ready := map[string]string{}
	for _, it := range next.Items {
		ready[it.ID] = render(it)
	}
	got := stale.StaleInProgress[0]
	if got.ID != wip.ID.String() || got.ProjectSlug != "alpha" || got.Ref != wip.Ref || got.Body != "body" ||
		got.DueAt == nil || !got.DueAt.Equal(due) || got.Recur == nil || *got.Recur != "P1W" || len(got.Tags) != 1 {
		t.Fatalf("stale in-progress item lost fields: %s", render(got))
	}
	if render(got) != ready[wip.ID.String()] {
		t.Fatalf("stale in-progress renders differently from next_action:\n%s\n%s", render(got), ready[wip.ID.String()])
	}
	if b := stale.UntriagedBugs[0]; b.ID != bug.ID.String() || render(b) != ready[bug.ID.String()] {
		t.Fatalf("untriaged bug renders differently from next_action:\n%s\n%s", render(b), ready[bug.ID.String()])
	}
}
