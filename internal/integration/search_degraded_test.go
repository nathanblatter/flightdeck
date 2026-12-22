package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jackc/pgx/v5/pgtype"

	"flightdeck/internal/embed"
	"flightdeck/internal/mcp"
	"flightdeck/internal/service"
	"flightdeck/internal/store"
)

// fakeEmbeddings stands in for the OpenAI embeddings API: every input embeds to
// the unit vector along axis 0, after an adjustable delay. It counts requests
// so a test can prove a repeat was served from the cache, not paid for twice.
type fakeEmbeddings struct {
	srv    *httptest.Server
	calls  atomic.Int64
	done   atomic.Int64 // responses fully written
	delay  atomic.Int64 // nanoseconds
	status atomic.Int64 // 0 = 200
}

func newFakeEmbeddings(t *testing.T) *fakeEmbeddings {
	t.Helper()
	f := &fakeEmbeddings{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		defer f.done.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		time.Sleep(time.Duration(f.delay.Load()))
		if st := int(f.status.Load()); st != 0 {
			w.WriteHeader(st)
			_, _ = w.Write([]byte(`{"error":{"message":"boom","type":"server_error"}}`))
			return
		}
		type row struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		out := struct {
			Data []row `json:"data"`
		}{}
		for i := range req.Input {
			v := make([]float32, embed.Dims)
			v[0] = 1
			out.Data = append(out.Data, row{Index: i, Embedding: v})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// semanticFixture builds a service whose embedding client talks to the fake,
// with no Redis (so the in-process cache layer is what is under test), plus one
// item only meaning can find and one only keywords can find.
func semanticFixture(t *testing.T, warm, cold time.Duration) (*fakeEmbeddings, *store.Store, *service.Service, pgtype.UUID, store.Item, store.Item) {
	t.Helper()
	f := newFakeEmbeddings(t)
	t.Setenv("OPENAI_API_KEY", "test-key-not-real")
	t.Setenv("OPENAI_BASE_URL", f.srv.URL)
	t.Setenv("FLIGHTDECK_REDIS_URL", "")
	t.Setenv("REDIS_URL", "")
	t.Cleanup(service.SetEmbedDeadlinesForTest(warm, cold, time.Minute))

	st, svc := setup(t)
	p := mkProject(t, st, "sem")
	// Found only by meaning: no word in common with the query, embedding on
	// the same axis the fake returns for every query.
	semantic := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "nightly dump rotation"}, "t")
	mustSetEmbedding(t, st, semantic.ID, unitVec(0))
	// Found only by keyword: shares a word, embedding orthogonal to the query.
	lexical := mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "backup retention policy"}, "t")
	mustSetEmbedding(t, st, lexical.ID, unitVec(1))
	return f, st, svc, pgtype.UUID{Bytes: p.ID, Valid: true}, semantic, lexical
}

func refs(items []itemRef) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Ref
	}
	return out
}

type itemRef struct{ Ref string }

func has(list []string, ref string) bool {
	for _, r := range list {
		if r == ref {
			return true
		}
	}
	return false
}

func searchRefs(t *testing.T, svc *service.Service, q string, proj pgtype.UUID) ([]string, service.SearchInfo) {
	t.Helper()
	items, _, info, err := svc.SearchSmart(context.Background(), q, proj, nil, nil, 0, 0)
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	out := make([]itemRef, len(items))
	for i, it := range items {
		out[i] = itemRef{it.Ref}
	}
	return refs(out), info
}

// A warm embedding call returns the blend: the keyword match and the
// meaning-only match together, and nothing to report.
func TestSearchWarmPathIsBlended(t *testing.T) {
	f, _, svc, proj, semantic, lexical := semanticFixture(t, 5*time.Second, 5*time.Second)

	got, info := searchRefs(t, svc, "backup", proj)
	if !has(got, lexical.Ref) || !has(got, semantic.Ref) {
		t.Fatalf("blended search returned %v, want both %s (keyword) and %s (semantic)", got, lexical.Ref, semantic.Ref)
	}
	if info.SemanticSkipped != "" || info.Notices() != nil {
		t.Fatalf("a healthy search must report nothing, got %+v", info)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("embedding calls = %d, want 1", n)
	}
}

// The bug in flightdeck-118: the embedding misses its deadline. The search must
// say its results are keyword-only, the embed must still finish and be cached,
// and the same query repeated must return the blend without a second API call.
func TestSearchReportsSkippedSemanticAndCachesTheLateEmbed(t *testing.T) {
	f, _, svc, proj, semantic, lexical := semanticFixture(t, 30*time.Millisecond, 30*time.Millisecond)
	f.delay.Store(int64(400 * time.Millisecond))

	start := time.Now()
	got, info := searchRefs(t, svc, "backup", proj)
	if waited := time.Since(start); waited > 350*time.Millisecond {
		t.Fatalf("search waited %s for a slow embed; the deadline did not hold", waited)
	}
	if !has(got, lexical.Ref) {
		t.Fatalf("keyword match missing from degraded search: %v", got)
	}
	if has(got, semantic.Ref) {
		t.Fatalf("semantic match present although the embed cannot have finished: %v", got)
	}
	if info.SemanticSkipped != service.SemanticSkippedTimeout {
		t.Fatalf("SemanticSkipped = %q, want %q", info.SemanticSkipped, service.SemanticSkippedTimeout)
	}
	if n := info.Notices(); len(n) != 1 || !strings.Contains(n[0], "keyword-only") {
		t.Fatalf("degraded search must carry one keyword-only notice, got %v", n)
	}

	// The call was not cancelled with the search: it completes on its own.
	deadline := time.Now().Add(5 * time.Second)
	for f.done.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the late embedding call never completed (was it cancelled with the request?)")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// ... and its vector reaches the cache shortly after the response is read.
	var again []string
	for {
		again, info = searchRefs(t, svc, "backup", proj)
		if info.SemanticSkipped == "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if info.SemanticSkipped != "" {
		t.Fatalf("repeat of a timed-out query still degraded: %+v", info)
	}
	if !has(again, lexical.Ref) || !has(again, semantic.Ref) {
		t.Fatalf("repeat returned %v, want the blend of %s and %s", again, lexical.Ref, semantic.Ref)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("embedding calls = %d, want 1: the repeat must be a cache hit, not a second paid call", n)
	}
}

// The first embed after an idle spell gets the longer cold deadline; once the
// client is warm, the short deadline applies again.
func TestSearchColdDeadlineOnlyWhenCold(t *testing.T) {
	f, _, svc, proj, semantic, _ := semanticFixture(t, 30*time.Millisecond, 5*time.Second)
	f.delay.Store(int64(200 * time.Millisecond))

	// Cold (the client has never completed a call): 200 ms fits in 5 s.
	got, info := searchRefs(t, svc, "backup", proj)
	if info.SemanticSkipped != "" || !has(got, semantic.Ref) {
		t.Fatalf("cold search should have waited for the embed: refs=%v info=%+v", got, info)
	}

	// Warm now: a different (uncached) query gets only the 30 ms deadline.
	got, info = searchRefs(t, svc, "retention", proj)
	if info.SemanticSkipped != service.SemanticSkippedTimeout || has(got, semantic.Ref) {
		t.Fatalf("warm search should have hit the short deadline: refs=%v info=%+v", got, info)
	}
}

// An embedding call that fails outright is reported too, with its own reason.
func TestSearchReportsFailedEmbed(t *testing.T) {
	f, _, svc, proj, _, lexical := semanticFixture(t, 5*time.Second, 5*time.Second)
	f.status.Store(http.StatusInternalServerError)

	got, info := searchRefs(t, svc, "backup", proj)
	if !has(got, lexical.Ref) {
		t.Fatalf("keyword match missing: %v", got)
	}
	if info.SemanticSkipped != service.SemanticSkippedError {
		t.Fatalf("SemanticSkipped = %q, want %q", info.SemanticSkipped, service.SemanticSkippedError)
	}
	if n := info.Notices(); len(n) != 1 || !strings.Contains(n[0], "failed") {
		t.Fatalf("want one 'failed' notice, got %v", n)
	}
}

// Semantic recall that was never attempted by design is not a degradation and
// must not produce a notice: embeddings off, or lexical recall already rich.
func TestSearchNoNoticeWhenSemanticNotAttempted(t *testing.T) {
	st, svc := setup(t) // no OPENAI_API_KEY: embeddings disabled
	p := mkProject(t, st, "plain")
	mkItem(t, svc, store.CreateItemParams{ProjectID: p.ID, Title: "backup retention policy"}, "t")
	_, info := searchRefs(t, svc, "backup", pgtype.UUID{Bytes: p.ID, Valid: true})
	if info.SemanticSkipped != "" || info.Notices() != nil {
		t.Fatalf("embeddings-off search must not report a skip, got %+v", info)
	}
}

// The MCP search response is the contract agents read: `notices` is present
// with the exact line when the semantic tier was skipped, and absent otherwise.
func TestMCPSearchNoticesShape(t *testing.T) {
	f, st, svc, _, _, lexical := semanticFixture(t, 30*time.Millisecond, 30*time.Millisecond)
	f.delay.Store(int64(400 * time.Millisecond))
	srv := httptest.NewServer(mcp.NewHandler(st, svc, "test", nil))
	defer srv.Close()

	call := func(q string) map[string]json.RawMessage {
		t.Helper()
		res := callTool(t, srv.URL, "search", map[string]any{"query": q, "project": "sem"})
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(res.Content[0].(*mcpsdk.TextContent).Text), &out); err != nil {
			t.Fatalf("search result is not JSON: %v", err)
		}
		return out
	}

	out := call("backup")
	const want = `["Semantic (meaning-based) recall was skipped for this search: the query embedding did not arrive in time. These results are keyword-only, so finding nothing here is weaker evidence that nothing is filed. The embedding is finishing in the background; repeat the same query to get the blended results."]`
	if got := string(out["notices"]); got != want {
		t.Fatalf("notices =\n%s\nwant\n%s", got, want)
	}
	if !strings.Contains(string(out["items"]), lexical.Ref) {
		t.Fatalf("degraded search lost its keyword match: %s", out["items"])
	}
	for _, k := range []string{"query", "items", "activity"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("search response lost %q: %v", k, out)
		}
	}

	// Healthy search: no notices key at all.
	f.delay.Store(0)
	service.SetEmbedDeadlinesForTest(5*time.Second, 5*time.Second, time.Minute)
	out = call("retention")
	if _, ok := out["notices"]; ok {
		t.Fatalf("healthy search must omit notices, got %s", out["notices"])
	}
	if len(out) != 3 {
		t.Fatalf("healthy search response should be exactly query/items/activity, got %d keys", len(out))
	}
}
