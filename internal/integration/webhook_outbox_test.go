package integration

import (
	"context"
	"testing"
	"time"

	"flightdeck/internal/store"
)

// flightdeck-108: with no webhook subscribed, writes leave no outbox rows (the
// worker used to mark them "delivered" to nobody).
func TestOutboxSkippedWithoutSubscriber(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")
	it := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "task"}, "tester")
	done := "done"
	if _, err := svc.UpdateItem(ctx, store.UpdateItemParams{ID: it.ID, Status: &done}, "tester"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := svc.LogActivity(ctx, store.CreateActivityParams{ProjectID: p.ID, Body: ptr("note")}); err != nil {
		t.Fatalf("log activity: %v", err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhook_events`); n != 0 {
		t.Fatalf("outbox rows = %d, want 0", n)
	}
	// The writes themselves landed.
	if n := countRows(t, st, `SELECT count(*) FROM activity WHERE project_id = $1`, p.ID); n != 3 {
		t.Fatalf("activity rows = %d, want 3", n)
	}
}

// A webhook scoped to one project and one event only causes rows for that
// project and event; an inactive webhook causes none.
func TestOutboxFollowsSubscriptionScope(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	a := mkProject(t, st, "alpha")
	b := mkProject(t, st, "beta")
	if _, err := svc.CreateWebhook(ctx, store.CreateWebhookParams{
		Url:       "http://127.0.0.1:1/unused",
		ProjectID: store.PgUUID(a.ID),
		Events:    []string{"item.created"},
	}); err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	off := mkWebhook(t, svc, "")
	if _, err := st.Pool.Exec(ctx, `UPDATE webhooks SET active = false WHERE id = $1`, off.ID); err != nil {
		t.Fatal(err)
	}

	mkItem(t, svc, store.CreateItemParams{ProjectID: a.ID, Title: "in scope"}, "tester")
	mkItem(t, svc, store.CreateItemParams{ProjectID: b.ID, Title: "other project"}, "tester")
	if _, err := svc.LogActivity(ctx, store.CreateActivityParams{ProjectID: a.ID, Body: ptr("other event")}); err != nil {
		t.Fatalf("log activity: %v", err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhook_events`); n != 1 {
		t.Fatalf("outbox rows = %d, want 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhook_events WHERE event = 'item.created' AND project_id = $1`, a.ID); n != 1 {
		t.Fatalf("in-scope rows = %d, want 1", n)
	}
}

// A write racing a webhook creation must not miss it: while CreateWebhook's
// transaction is open (lock held, row inserted but not committed), a write
// waits, and once the webhook commits the write sees it and enqueues.
func TestOutboxWaitsForConcurrentWebhookCreation(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	p := mkProject(t, st, "alpha")

	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := st.Queries.WithTx(tx)
	if err := q.LockWebhookSubscriptionsExclusive(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateWebhook(ctx, store.CreateWebhookParams{Url: "http://127.0.0.1:1/unused"}); err != nil {
		t.Fatal(err)
	}

	errc := make(chan error, 1)
	go func() {
		_, err := svc.CreateItem(ctx, store.CreateItemParams{ProjectID: p.ID, Title: "racing"}, "tester")
		errc <- err
	}()
	select {
	case err := <-errc:
		t.Fatalf("write finished while webhook creation was uncommitted (err=%v); it should wait", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("create item: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write still blocked after webhook creation committed")
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhook_events WHERE event = 'item.created'`); n != 1 {
		t.Fatalf("outbox rows = %d, want 1 (the write must see the webhook committed before it)", n)
	}
}

// The other order: a write already past its subscriber check holds the lock
// shared, so CreateWebhook waits for it to commit (that write predates the
// webhook and is correctly not enqueued for it).
func TestWebhookCreationWaitsForInFlightWrite(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()

	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := st.Queries.WithTx(tx).LockWebhookSubscriptionsShared(ctx); err != nil {
		t.Fatal(err)
	}

	errc := make(chan error, 1)
	go func() {
		_, err := svc.CreateWebhook(ctx, store.CreateWebhookParams{Url: "http://127.0.0.1:1/unused"})
		errc <- err
	}()
	select {
	case err := <-errc:
		t.Fatalf("webhook created while a write held the shared lock (err=%v); it should wait", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("create webhook: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("webhook creation still blocked after the write committed")
	}
}
