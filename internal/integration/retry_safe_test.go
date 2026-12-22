package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"flightdeck/internal/api"
	"flightdeck/internal/mcp"
	"flightdeck/internal/store"
)

// flightdeck-126: agent writes are safe to retry. A repeated complete_item
// logs its decision once, log_activity and add_item_ref take retries without
// duplicating, and overlapping completions of a recurring item spawn exactly
// one successor.

// waitForLockWaiters blocks until n backends in this database are waiting on a
// row lock, so a test can line up concurrent writers behind a held lock.
func waitForLockWaiters(t *testing.T, st *store.Store, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := countRows(t, st, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`)
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d writers reached the lock", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Two overlapping completions of one recurring item, lined up behind a row
// lock the test holds so they truly overlap: the first closes it and spawns
// the successor, the second waits, sees done, and writes neither a second
// status_change nor a second successor. Covers complete_item twice and
// complete_item racing update_item(status=done).
func TestConcurrentCompletionsSpawnOneSuccessor(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "life")

	complete := func(id uuid.UUID) error {
		_, err := svc.CompleteItemResult(ctx, id, "renewed", "", "agent")
		return err
	}
	update := func(id uuid.UUID) error {
		_, err := svc.UpdateItemResult(ctx, store.UpdateItemParams{ID: id, Status: ptr("done")}, "agent")
		return err
	}
	for name, writers := range map[string][2]func(uuid.UUID) error{
		"complete+complete": {complete, complete},
		"complete+update":   {complete, update},
		"update+update":     {update, update},
	} {
		t.Run(name, func(t *testing.T) {
			due := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
			it := mkItem(t, svc, store.CreateItemParams{
				ProjectID: p.ID, Title: "registration " + name, Status: ptr("todo"), DueAt: &due, Recur: ptr("P1Y"),
			}, "t")

			// Hold the row lock so both writers start before either can finish.
			hold, err := st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := hold.Exec(ctx, `SELECT 1 FROM items WHERE id = $1 FOR UPDATE`, it.ID); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, w := range writers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = w(it.ID)
				}()
			}
			waitForLockWaiters(t, st, 2)
			if err := hold.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("writer %d: %v", i, err)
				}
			}

			if n := countRows(t, st, `SELECT count(*) FROM items WHERE title = $1`, it.Title); n != 2 {
				t.Fatalf("items titled %q = %d, want 2 (the item and one successor)", it.Title, n)
			}
			if n := countRows(t, st, `SELECT count(*) FROM item_links WHERE from_item_id = $1`, it.ID); n != 1 {
				t.Fatalf("successor links = %d, want 1", n)
			}
			if n := countRows(t, st, `SELECT count(*) FROM activity WHERE item_id = $1 AND kind = 'status_change'`, it.ID); n != 1 {
				t.Fatalf("status_change rows = %d, want 1", n)
			}
			if name == "complete+complete" {
				if n := countRows(t, st, `SELECT count(*) FROM activity WHERE item_id = $1 AND kind = 'decision'`, it.ID); n != 1 {
					t.Fatalf("decision rows = %d, want 1", n)
				}
			}
		})
	}
}

// complete_item retried after it succeeded logs the decision once; a new why
// on the done item is still recorded.
func TestCompleteItemRetryLogsOneDecision(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "task"}, "t")
	for range 3 {
		if _, err := svc.CompleteItem(ctx, it.ID, "shipped in #31", "", "agent"); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE item_id=$1 AND kind='decision'`, it.ID); n != 1 {
		t.Fatalf("decision rows after 3 identical completes = %d, want 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE item_id=$1 AND kind='status_change'`, it.ID); n != 1 {
		t.Fatalf("status_change rows = %d, want 1", n)
	}
	if _, err := svc.CompleteItem(ctx, it.ID, "follow-up: also verified on stage", "", "agent"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE item_id=$1 AND kind='decision'`, it.ID); n != 2 {
		t.Fatalf("decision rows after a new why = %d, want 2", n)
	}

	// The same over MCP.
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()
	other := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "other"}, "t")
	for range 2 {
		callTool(t, srv.URL, "complete_item", map[string]any{"item": other.Ref, "why": "done and dusted"})
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE item_id=$1 AND kind='decision'`, other.ID); n != 1 {
		t.Fatalf("MCP: decision rows after 2 identical complete_item calls = %d, want 1", n)
	}
}

func TestLogActivityIdempotencyKey(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	a := mkProject(t, st, "alpha")
	b := mkProject(t, st, "beta")
	mkWebhook(t, svc, "")
	params := func(project uuid.UUID, actor, key, body string) store.CreateActivityParams {
		return store.CreateActivityParams{
			ProjectID: project, Kind: ptr("progress"), Actor: ptr(actor), Body: ptr(body), IdempotencyKey: ptr(key),
		}
	}

	first, err := svc.LogActivity(ctx, params(a.ID, "agent", "k1", "deployed"))
	if err != nil {
		t.Fatal(err)
	}
	// A retry returns the first row unchanged, even if the body drifted.
	again, err := svc.LogActivity(ctx, params(a.ID, "agent", "k1", "deployed (retry)"))
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || again.Body != "deployed" {
		t.Fatalf("retry returned %v %q, want the first row %v", again.ID, again.Body, first.ID)
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE kind='progress'`); n != 1 {
		t.Fatalf("progress rows = %d, want 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhook_events WHERE event='activity.logged'`); n != 1 {
		t.Fatalf("activity.logged events = %d, want 1", n)
	}
	// Scope is project + actor: the same key elsewhere is a different write.
	if _, err := svc.LogActivity(ctx, params(a.ID, "other-agent", "k1", "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.LogActivity(ctx, params(b.ID, "agent", "k1", "x")); err != nil {
		t.Fatal(err)
	}
	// No key (nil or empty): every call writes, as before.
	for range 2 {
		if _, err := svc.LogActivity(ctx, store.CreateActivityParams{ProjectID: a.ID, Kind: ptr("comment"), Actor: ptr("agent"), Body: ptr("same")}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.LogActivity(ctx, params(a.ID, "agent", "", "same-empty-key")); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity`); n != 3+4 {
		t.Fatalf("activity rows = %d, want 7", n)
	}
}

// Concurrent retries with one key write one row; the losers get the winner's.
func TestLogActivityConcurrentSameKey(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	const n = 8
	ids := make([]uuid.UUID, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			row, err := svc.LogActivity(ctx, store.CreateActivityParams{
				ProjectID: p.ID, Kind: ptr("decision"), Actor: ptr("agent"), Body: ptr("chose X"), IdempotencyKey: ptr("race"),
			})
			ids[i], errs[i] = row.ID, err
		}()
	}
	close(start)
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("writer %d got row %v, writer 0 got %v", i, ids[i], ids[0])
		}
	}
	if got := countRows(t, st, `SELECT count(*) FROM activity WHERE kind='decision'`); got != 1 {
		t.Fatalf("decision rows = %d, want 1", got)
	}
}

// The key over both front ends.
func TestLogActivityIdempotencyKeyMCPAndREST(t *testing.T) {
	st, svc := setup(t)
	mkProject(t, st, "alpha")
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()
	args := map[string]any{"project": "alpha", "kind": "progress", "body": "step 1 done", "idempotency_key": "mcp-1"}
	r1 := toolJSON[struct{ ID string }](t, callTool(t, srv.URL, "log_activity", args))
	r2 := toolJSON[struct{ ID string }](t, callTool(t, srv.URL, "log_activity", args))
	if r1.ID == "" || r1.ID != r2.ID {
		t.Fatalf("MCP retry returned %q then %q", r1.ID, r2.ID)
	}

	key := writeKey(t, st)
	mux := http.NewServeMux()
	mux.Handle("/api/", api.New(st, svc).Routes())
	ts := httptest.NewServer(mux)
	defer ts.Close()
	body := map[string]any{"project": "alpha", "kind": "progress", "body": "step 2 done", "idempotency_key": "rest-1"}
	var restIDs []string
	for range 2 {
		resp, b := doJSON(t, http.MethodPost, ts.URL+"/api/activity", key, body, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST /activity: %d %s", resp.StatusCode, b)
		}
		restIDs = append(restIDs, decode[struct{ ID string }](t, b).ID)
	}
	if restIDs[0] != restIDs[1] {
		t.Fatalf("REST retry returned %v", restIDs)
	}
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE kind='progress'`); n != 2 {
		t.Fatalf("progress rows = %d, want 2 (one per key)", n)
	}
}

func TestAddItemRefIdempotent(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "task"}, "t")

	first, err := svc.AddItemRef(ctx, it.ID, "pr", "https://github.com/o/r/pull/1", "the PR")
	if err != nil {
		t.Fatal(err)
	}
	again, err := svc.AddItemRef(ctx, it.ID, "pr", "https://github.com/o/r/pull/1", "relabelled")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || again.Label != "the PR" {
		t.Fatalf("retry returned %v %q, want the first ref %v", again.ID, again.Label, first.ID)
	}
	// Default kind is url: "" and "url" are the same ref.
	u1, _ := svc.AddItemRef(ctx, it.ID, "", "https://example.com", "")
	u2, _ := svc.AddItemRef(ctx, it.ID, "url", "https://example.com", "")
	if u1.ID != u2.ID || u1.Kind != "url" {
		t.Fatalf("default-kind ref not deduped: %v/%s vs %v", u1.ID, u1.Kind, u2.ID)
	}
	// A different kind with the same value is a different ref.
	if _, err := svc.AddItemRef(ctx, it.ID, "branch", "https://github.com/o/r/pull/1", ""); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_refs WHERE item_id=$1`, it.ID); n != 3 {
		t.Fatalf("refs = %d, want 3", n)
	}

	// Concurrent adds of one ref write one row.
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = svc.AddItemRef(ctx, it.ID, "commit", "abc123", fmt.Sprint(i))
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_refs WHERE item_id=$1 AND ref='abc123'`, it.ID); n != 1 {
		t.Fatalf("concurrent refs = %d, want 1", n)
	}

	// Over MCP too.
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()
	for range 2 {
		callTool(t, srv.URL, "add_item_ref", map[string]any{"item": it.Ref, "kind": "file", "ref": "internal/service/features.go"})
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_refs WHERE item_id=$1 AND kind='file'`, it.ID); n != 1 {
		t.Fatalf("MCP refs = %d, want 1", n)
	}
}
