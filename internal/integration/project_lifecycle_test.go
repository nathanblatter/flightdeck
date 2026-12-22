package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"testing"
	"time"

	"flightdeck/internal/service"
	"flightdeck/internal/store"
)

func setStatus(t *testing.T, svc *service.Service, slug, status string) store.Project {
	t.Helper()
	p, err := svc.UpdateProject(context.Background(), store.UpdateProjectParams{Slug: slug, Status: &status})
	if err != nil {
		t.Fatalf("set %s to %s: %v", slug, status, err)
	}
	return p
}

// A project starts in_progress, takes every lifecycle status, and still
// accepts the pre-lifecycle "active" as a way of saying in_progress.
func TestProjectLifecycleStatuses(t *testing.T) {
	st, svc := setup(t)
	p := mkProject(t, st, "life")
	if p.Status != "in_progress" {
		t.Fatalf("default status = %s, want in_progress", p.Status)
	}
	for _, s := range service.ValidProjectStatus {
		if got := setStatus(t, svc, "life", s); got.Status != s {
			t.Fatalf("status after update = %s, want %s", got.Status, s)
		}
	}
	if got := setStatus(t, svc, "life", "active"); got.Status != "in_progress" {
		t.Fatalf("active stored as %s, want in_progress", got.Status)
	}
	active := "active"
	if _, err := st.UpdateProject(context.Background(), store.UpdateProjectParams{Slug: "life", Status: &active}); err == nil {
		t.Fatal("CHECK constraint let the retired 'active' status be stored")
	}
}

// Moving a project between columns is recorded like an item move: one
// project-level status_change activity per real change, none for a no-op.
func TestProjectStatusChangeLogsActivity(t *testing.T) {
	st, svc := setup(t)
	p := mkProject(t, st, "moved")
	mkWebhook(t, svc, "")
	setStatus(t, svc, "moved", "idea")
	setStatus(t, svc, "moved", "idea")
	setStatus(t, svc, "moved", "backlog")
	name := "renamed"
	if _, err := svc.UpdateProject(context.Background(), store.UpdateProjectParams{Slug: "moved", Name: &name}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	rows, err := st.Pool.Query(context.Background(),
		`SELECT body FROM activity WHERE project_id = $1 AND kind = 'status_change' AND item_id IS NULL ORDER BY created_at, id`, p.ID)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var bodies []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			t.Fatalf("scan: %v", err)
		}
		bodies = append(bodies, b)
	}
	want := []string{"project in_progress → idea", "project idea → backlog"}
	if !slices.Equal(bodies, want) {
		t.Fatalf("status_change activity = %q, want %q", bodies, want)
	}
	if n := countRows(t, st, `SELECT count(*) FROM webhook_events WHERE event = 'project.status_changed'`); n != 2 {
		t.Fatalf("project.status_changed events = %d, want 2", n)
	}
}

// Idea and backlog projects exist without polluting the working views: they
// are absent from the global context, the agenda and next_action, and present
// when the call asks for them.
func TestIdeaAndBacklogProjectsStayOffDefaultViews(t *testing.T) {
	st, svc := setup(t)
	ctx := context.Background()
	due := time.Now().Add(24 * time.Hour)
	for slug, status := range map[string]string{
		"working": "in_progress", "stuck": "blocked", "someday": "idea", "queued": "backlog",
	} {
		p := mkProject(t, st, slug)
		setStatus(t, svc, slug, status)
		mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: slug + " item", Status: ptr("todo"), DueAt: &due}, "t")
	}
	live := []string{"stuck", "working"}

	gc, err := svc.GlobalContext(ctx, service.VerbosityCompact, "")
	if err != nil {
		t.Fatalf("global context: %v", err)
	}
	var inGlobal []string
	for _, o := range gc.Projects {
		inGlobal = append(inGlobal, o.Project.Slug)
	}
	sort.Strings(inGlobal)
	if !slices.Equal(inGlobal, live) {
		t.Fatalf("global context projects = %v, want %v", inGlobal, live)
	}

	ag, err := svc.Agenda(ctx, 7)
	if err != nil {
		t.Fatalf("agenda: %v", err)
	}
	var inAgenda []string
	for _, e := range ag.Upcoming {
		inAgenda = append(inAgenda, e.Project)
	}
	sort.Strings(inAgenda)
	if !slices.Equal(inAgenda, live) {
		t.Fatalf("agenda projects = %v, want %v", inAgenda, live)
	}

	next, err := svc.NextAction(ctx, "", 50)
	if err != nil {
		t.Fatalf("next action: %v", err)
	}
	var inNext []string
	for _, it := range next.Items {
		inNext = append(inNext, it.ProjectSlug)
	}
	sort.Strings(inNext)
	if !slices.Equal(inNext, live) {
		t.Fatalf("next_action projects = %v, want %v", inNext, live)
	}
	named, err := svc.NextAction(ctx, "someday", 50)
	if err != nil {
		t.Fatalf("next action (named): %v", err)
	}
	if len(named.Items) != 1 || named.Items[0].ProjectSlug != "someday" {
		t.Fatalf("next_action for a named idea project = %+v, want its one item", named.Items)
	}

	list := func(status *string) []string {
		ps, err := st.ListProjects(ctx, store.ListProjectsParams{Status: status, IncludePrivate: true})
		if err != nil {
			t.Fatalf("list projects: %v", err)
		}
		var slugs []string
		for _, p := range ps {
			slugs = append(slugs, p.Slug)
		}
		sort.Strings(slugs)
		return slugs
	}
	if got := list(ptr("active")); !slices.Equal(got, live) {
		t.Fatalf("status=active lists %v, want %v", got, live)
	}
	if got := list(ptr("idea")); !slices.Equal(got, []string{"someday"}) {
		t.Fatalf("status=idea lists %v", got)
	}
	if got := list(nil); len(got) != 4 {
		t.Fatalf("unfiltered listing = %v, want all four", got)
	}
}

// Quick capture offers every project that is not shelved, idea-stage ones
// included: a loose thought is exactly what lands on an idea project.
func TestIngestProjectsOffersIdeaProjects(t *testing.T) {
	ts, st, svc, key := setupHTTP(t)
	for slug, status := range map[string]string{"alpha": "in_progress", "someday": "idea", "shelved": "paused", "shipped": "done"} {
		mkProject(t, st, slug)
		setStatus(t, svc, slug, status)
	}
	resp, body := doJSON(t, "GET", ts.URL+"/api/ingest/projects", key, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("projects: status %d: %s", resp.StatusCode, body)
	}
	var slugs []string
	if err := json.Unmarshal(body, &slugs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	sort.Strings(slugs)
	if want := []string{"alpha", "someday"}; !slices.Equal(slugs, want) {
		t.Fatalf("capture picker = %v, want %v", slugs, want)
	}
}
