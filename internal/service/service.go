// Package service holds the small amount of cross-cutting business logic shared
// by the HTTP API and the MCP server: creating an item also appends a `created`
// activity, and a status change appends a `status_change` activity. Keeping it
// here (rather than in handlers) is what makes the activity log trustworthy no
// matter whether a write arrives over REST, MCP, or the kanban board.
package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"flightdeck/internal/auth"
	"flightdeck/internal/blob"
	"flightdeck/internal/dto"
	"flightdeck/internal/embed"
	"flightdeck/internal/metrics"
	"flightdeck/internal/pgvec"
	"flightdeck/internal/store"
)

type Service struct {
	St     *store.Store
	hc     *http.Client
	cache  *ttlCache
	emb    *embed.Client
	vcache *vecCache
	sf     singleflight.Group // collapses concurrent identical orient reads
	embSF  singleflight.Group // one in-flight embed per query text
	hub    *Hub               // in-process pub/sub for live UI (SSE)
	blob   blob.Store         // object storage for attachments; nil = disabled

	// settings is the atomic snapshot of the settings table (instance name,
	// feature flags); see ReloadSettings in settings.go.
	settings atomic.Pointer[instanceSettings]
}

func New(st *store.Store) *Service {
	emb := embed.NewFromEnv()
	s := &Service{
		St:     st,
		hc:     &http.Client{Timeout: 10 * time.Second},
		cache:  newTTLCache(3 * time.Second),
		emb:    emb,
		vcache: newVecCache(emb.Model()),
		hub:    NewHub(),
	}
	s.ReloadSettings(context.Background())
	return s
}

// Hub exposes the live-event bus so the HTTP layer can serve SSE subscribers.
func (s *Service) Hub() *Hub { return s.hub }

func strptr(s string) *string { return &s }

// CreateItem inserts an item and appends a `created` activity in one tx. When an
// idempotency_key is supplied, a prior item with that key is returned unchanged
// (no duplicate, no new activity) — making creation safe to retry in autonomous
// loops across interruptions and context compactions.
func (s *Service) CreateItem(ctx context.Context, p store.CreateItemParams, actor string) (store.Item, error) {
	hasKey := p.IdempotencyKey != nil && *p.IdempotencyKey != ""
	idemParams := store.GetItemByIdempotencyKeyParams{ProjectID: p.ProjectID, IdempotencyKey: p.IdempotencyKey}
	if hasKey {
		if existing, err := s.St.GetItemByIdempotencyKey(ctx, idemParams); err == nil {
			return existing, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return store.Item{}, err
		}
	}
	var item store.Item
	err := s.St.WithTx(ctx, func(q *store.Queries) error {
		var err error
		item, err = s.createItemTx(ctx, q, p, actor)
		return err
	})
	if err != nil {
		// Lost an idempotency-key race: another caller inserted it first.
		if hasKey && isUniqueViolation(err) {
			if existing, gerr := s.St.GetItemByIdempotencyKey(ctx, idemParams); gerr == nil {
				return existing, nil
			}
		}
		return item, err
	}
	s.cache.clear()
	return item, nil
}

// createItemTx inserts one item plus its `created` activity and outbox event on
// an existing transaction's queryset. Kept separate from CreateItem so a batch
// can run many creates in a single tx (see BulkCreateItems). Honors an
// idempotency key by returning a prior item unchanged; the check runs inside the
// tx so it also sees items created earlier in the same batch.
func (s *Service) createItemTx(ctx context.Context, q *store.Queries, p store.CreateItemParams, actor string) (store.Item, error) {
	if p.IdempotencyKey != nil && *p.IdempotencyKey != "" {
		existing, err := q.GetItemByIdempotencyKey(ctx, store.GetItemByIdempotencyKeyParams{
			ProjectID: p.ProjectID, IdempotencyKey: p.IdempotencyKey,
		})
		if err == nil {
			return existing, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return store.Item{}, err
		}
	}
	item, err := q.CreateItem(ctx, p)
	if err != nil {
		return store.Item{}, err
	}
	// Creating an item straight into done is a transition into done too.
	if item.Status == "done" {
		if err := requireCriteriaMet(item); err != nil {
			return store.Item{}, err
		}
	}
	_, err = q.CreateActivity(ctx, store.CreateActivityParams{
		ProjectID: item.ProjectID,
		ItemID:    store.PgUUID(item.ID),
		Kind:      strptr("created"),
		Actor:     strptr(actor),
		Body:      strptr(fmt.Sprintf("created %s: %s", item.Type, item.Title)),
	})
	if err != nil {
		return store.Item{}, err
	}
	if err := s.enqueue(ctx, q, item.ProjectID, "item.created", dto.ToItem(item)); err != nil {
		return store.Item{}, err
	}
	return item, nil
}

// isUniqueViolation reports whether err is a Postgres unique-constraint error.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// UpdateItem applies a patch and, if the status changed, appends a
// `status_change` activity recording the from→to move. Moving a recurring
// item to done also spawns its successor; see UpdateItemResult for that.
func (s *Service) UpdateItem(ctx context.Context, p store.UpdateItemParams, actor string) (store.Item, error) {
	w, err := s.UpdateItemResult(ctx, p, actor)
	return w.Item, err
}

// UpdateItemResult is UpdateItem returning the full write: the item and, when
// the patch moved a recurring item to done, the spawned successor.
func (s *Service) UpdateItemResult(ctx context.Context, p store.UpdateItemParams, actor string) (ItemWrite, error) {
	var w ItemWrite
	err := s.St.WithTx(ctx, func(q *store.Queries) error {
		// Locked: an overlapping write to the same item waits here and then
		// reads this one's result, so prev is never stale (flightdeck-126).
		prev, err := q.GetItemForUpdate(ctx, p.ID)
		if err != nil {
			return err
		}
		w.Item, err = q.UpdateItem(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			// The row exists (GetItem above succeeded), so a no-row update means
			// the expected_version guard didn't match: a concurrent edit.
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if err := checkClose(prev, w.Item); err != nil {
			return err
		}
		if p.Status != nil && *p.Status != prev.Status {
			if err := s.logStatusChange(ctx, q, prev, w.Item, actor); err != nil {
				return err
			}
		}
		if closedByWrite(prev, w.Item) {
			w.Spawned, err = s.spawnRecurrence(ctx, q, w.Item, actor)
			return err
		}
		return nil
	})
	if err == nil {
		s.cache.clear()
	}
	return w, err
}

// logStatusChange records an item's status move on the caller's transaction:
// a `status_change` activity (from → to) by actor, and an item.status_changed
// event for webhooks and the live UI. Every path that moves an item's status
// goes through it, which is what keeps the activity log trustworthy.
func (s *Service) logStatusChange(ctx context.Context, q *store.Queries, prev, next store.Item, actor string) error {
	if _, err := q.CreateActivity(ctx, store.CreateActivityParams{
		ProjectID: next.ProjectID,
		ItemID:    store.PgUUID(next.ID),
		Kind:      strptr("status_change"),
		Actor:     strptr(actor),
		Body:      strptr(fmt.Sprintf("%s → %s", prev.Status, next.Status)),
	}); err != nil {
		return err
	}
	return s.enqueue(ctx, q, next.ProjectID, "item.status_changed", map[string]any{
		"item": dto.ToItem(next), "from": prev.Status, "to": next.Status,
	})
}

// LogActivity appends a free-form activity row (decision/progress/comment) and
// enqueues an activity.logged event in the same transaction.
//
// With an idempotency key (p.IdempotencyKey, scoped to project and actor) a
// retry returns the row the first call wrote, unchanged, and writes nothing:
// the same contract as create_item's key. A concurrent duplicate loses on the
// unique index and is answered with the winner's row.
func (s *Service) LogActivity(ctx context.Context, p store.CreateActivityParams) (store.Activity, error) {
	hasKey := p.IdempotencyKey != nil && *p.IdempotencyKey != ""
	if !hasKey {
		p.IdempotencyKey = nil
	}
	prior := func() (store.Activity, error) {
		actor := ""
		if p.Actor != nil {
			actor = *p.Actor
		}
		return s.St.GetActivityByIdempotencyKey(ctx, store.GetActivityByIdempotencyKeyParams{
			ProjectID: p.ProjectID, Actor: actor, IdempotencyKey: p.IdempotencyKey,
		})
	}
	if hasKey {
		if existing, err := prior(); err == nil {
			return existing, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return store.Activity{}, err
		}
	}
	var row store.Activity
	err := s.St.WithTx(ctx, func(q *store.Queries) error {
		var err error
		row, err = q.CreateActivity(ctx, p)
		if err != nil {
			return err
		}
		return s.enqueue(ctx, q, row.ProjectID, "activity.logged", dto.ToActivity(row))
	})
	if err != nil {
		if hasKey && isUniqueViolation(err) {
			if existing, gerr := prior(); gerr == nil {
				return existing, nil
			}
		}
		return row, err
	}
	s.cache.clear()
	return row, nil
}

// ProjectContext builds the orient bundle for a single project. Verbosity
// controls body truncation (compact for agents, full for the UI). The dependent
// reads run in parallel, and the result is briefly cached (cleared on any write).
func (s *Service) ProjectContext(ctx context.Context, slug string, v Verbosity) (dto.ProjectContext, error) {
	key := "proj:" + slug + ":" + string(v)
	return cachedOrient(s, key, func() (dto.ProjectContext, error) {
		return s.buildProjectContext(ctx, slug, v, key)
	})
}

// cachedOrient serves an orient bundle from the short-lived cache, and on a
// miss collapses concurrent identical orients (common when several agents
// start on the same project at once) into one build; the rest share the
// result. build stores its bundle in the cache under key.
func cachedOrient[T any](s *Service, key string, build func() (T, error)) (T, error) {
	if cached, ok := s.cache.get(key); ok {
		return cached.(T), nil
	}
	res, err, _ := s.sf.Do(key, func() (any, error) {
		if cached, ok := s.cache.get(key); ok { // won a race while queued
			return cached.(T), nil
		}
		return build()
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return res.(T), nil
}

func (s *Service) buildProjectContext(ctx context.Context, slug string, v Verbosity, key string) (dto.ProjectContext, error) {
	p, err := s.St.GetProjectBySlug(ctx, slug)
	if err != nil {
		return dto.ProjectContext{}, err
	}
	itemMax, actMax := BodyLimits(v)
	refMax := referenceBodyLimit(v)
	openLimit, recentLimit := int32(50), int32(15)
	if v == VerbosityCompact {
		// Orient is paid in tokens on every session start; the compact bundle
		// keeps the top of the priority-ordered list and the latest decisions.
		// counts still report the totals, and list_items pages the rest.
		openLimit, recentLimit = compactOpenItems, compactRecentActivity
	}

	var (
		open         []store.Item
		reference    []store.Item
		recent       []store.Activity
		counts       []store.CountItemsByStatusForProjectRow
		edges        []store.ListBlockingEdgesByProjectRow
		rejected     []store.Activity
		sinceSummary int64
		children     []store.ListChildProjectsRow
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		open, err = s.St.ListOpenItemsByProject(gctx, store.ListOpenItemsByProjectParams{ProjectID: p.ID, Limit: openLimit})
		return
	})
	g.Go(func() (err error) {
		reference, err = s.St.ListReferenceItemsByProject(gctx, store.ListReferenceItemsByProjectParams{ProjectID: p.ID, Limit: referenceLimit})
		return
	})
	g.Go(func() (err error) {
		recent, err = s.St.ListRecentDecisionsByProject(gctx, store.ListRecentDecisionsByProjectParams{ProjectID: p.ID, Limit: recentLimit})
		return
	})
	g.Go(func() (err error) {
		counts, err = s.St.CountItemsByStatusForProject(gctx, p.ID)
		return
	})
	g.Go(func() (err error) {
		edges, err = s.St.ListBlockingEdgesByProject(gctx, p.ID)
		return
	})
	g.Go(func() (err error) {
		rejected, err = s.St.ListRejectedByProject(gctx, store.ListRejectedByProjectParams{ProjectID: p.ID, Limit: 15})
		return
	})
	g.Go(func() (err error) {
		sinceSummary, err = s.St.CountActivitySince(gctx, store.CountActivitySinceParams{ProjectID: p.ID, CreatedAt: p.UpdatedAt})
		return
	})
	g.Go(func() (err error) {
		children, err = s.St.ListChildProjects(gctx, &p.Slug)
		// The query stays unfiltered (PurgeProject needs to see archived
		// children too, or the FK would silently re-root them); orient just
		// doesn't want them in the brief.
		children = slices.DeleteFunc(children, func(c store.ListChildProjectsRow) bool {
			return c.Status == "archived"
		})
		return
	})
	if err := g.Wait(); err != nil {
		return dto.ProjectContext{}, err
	}

	blockedBy := make(map[uuid.UUID][]string, len(edges))
	for _, e := range edges {
		blockedBy[e.BlockedID] = append(blockedBy[e.BlockedID], e.BlockerTitle)
	}
	openItems := dto.ToItemsTrunc(open, itemMax)
	for i := range open {
		if blockers, ok := blockedBy[open[i].ID]; ok {
			openItems[i].Blocked = true
			openItems[i].BlockedBy = blockers
		}
		if v == VerbosityCompact {
			openItems[i] = openItems[i].Compact()
		}
	}
	countMap := make(map[string]int, len(counts))
	for _, c := range counts {
		countMap[c.Status] = int(c.N)
	}
	readyNext, nudges := orientHints(openItems, int(sinceSummary))
	bundle := dto.ProjectContext{
		Project:                dto.ToProject(p),
		OpenItems:              openItems,
		RecentActivity:         dto.ToActivitiesTrunc(recent, actMax),
		Counts:                 countMap,
		ReadyNext:              readyNext,
		Reference:              dto.ToReferenceBriefs(reference, refMax),
		Nudges:                 nudges,
		RejectedApproaches:     dto.ToActivitiesTrunc(rejected, actMax),
		SummaryUpdatedAt:       p.UpdatedAt,
		ActivitiesSinceSummary: int(sinceSummary),
	}
	if len(children) > 0 {
		bundle.Children = dto.ToProjectBriefs(children)
	}
	s.cache.set(key, bundle)
	return bundle, nil
}

// orientHints derives the "what's next + housekeeping" layer from the already
// loaded open items, so orient folds in next_action and stale signals without
// extra round trips. openItems must be priority-ordered with Blocked flags set.
// compactOpenItems / compactRecentActivity cap the compact orient bundle.
const (
	compactOpenItems      = 25
	compactRecentActivity = 10
	// referenceLimit caps the facts block in both verbosities; a project with
	// more reference items than this is filing work as facts.
	referenceLimit = 50
	// compactReferenceBody is the per-fact body cap in compact orient — a bit
	// under the open-item cap, since facts are read in aggregate and get_item
	// has the rest.
	compactReferenceBody = 200
)

func referenceBodyLimit(v Verbosity) int {
	if v == VerbosityFull {
		return 0
	}
	return compactReferenceBody
}

func orientHints(openItems []dto.Item, sinceSummary int) (readyNext []dto.ItemBrief, nudges []string) {
	const readyLimit = 3
	staleCutoff := time.Now().Add(-24 * time.Hour)
	var staleRefs []string
	for _, it := range openItems {
		if !it.Blocked && len(readyNext) < readyLimit {
			readyNext = append(readyNext, dto.ToItemBrief(it))
		}
		if it.Status == "in_progress" && it.UpdatedAt.Before(staleCutoff) {
			staleRefs = append(staleRefs, it.Ref)
		}
	}
	if n := len(staleRefs); n > 0 {
		nudges = append(nudges, fmt.Sprintf("%s in progress with no update in 24h+ (%s) — log progress or move it",
			plural(n, "item"), strings.Join(staleRefs, ", ")))
	}
	if sinceSummary >= 10 {
		nudges = append(nudges, fmt.Sprintf("summary may be stale: %d activities since it was last refreshed — consider update_project_summary", sinceSummary))
	}
	nudges = append(nudges, dueNudges(openItems, time.Now())...)
	return readyNext, nudges
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// GlobalContext builds the horizontal "load the map" view across active
// projects. Top items for every project come from one windowed query (no N+1),
// and the result is briefly cached (cleared on any write). domain narrows the
// map to life|school|work ("" = every domain). Private projects are never on
// the map: the caller must name them (ProjectContext) to see them, and no
// actor-based default decides that silently.
func (s *Service) GlobalContext(ctx context.Context, v Verbosity, domain string) (dto.GlobalContext, error) {
	key := "global:" + string(v) + ":" + domain
	return cachedOrient(s, key, func() (dto.GlobalContext, error) {
		return s.buildGlobalContext(ctx, v, domain, key)
	})
}

func (s *Service) buildGlobalContext(ctx context.Context, v Verbosity, domain string, key string) (dto.GlobalContext, error) {
	// "active" is the live set (in_progress or blocked): idea and backlog
	// projects exist without being worked, so they stay off the map.
	active := ProjectStatusActive
	var dom *string
	if domain != "" {
		dom = &domain
	}
	projects, err := s.St.ListProjects(ctx, store.ListProjectsParams{Status: &active, Domain: dom, IncludePrivate: false})
	if err != nil {
		return dto.GlobalContext{}, err
	}
	counts, err := s.ItemCountsByProject(ctx)
	if err != nil {
		return dto.GlobalContext{}, err
	}
	rows, err := s.St.ListTopOpenItemsPerProject(ctx, 5)
	if err != nil {
		return dto.GlobalContext{}, err
	}
	topByProject := make(map[uuid.UUID][]dto.ItemBrief, len(projects))
	for _, r := range rows {
		topByProject[r.ProjectID] = append(topByProject[r.ProjectID], dto.ToItemBrief(dto.TopOpenRowToItem(r, 0)))
	}
	out := dto.GlobalContext{Projects: make([]dto.ProjectOverview, 0, len(projects))}
	// The agenda leads the map, but only when something is dated — an empty
	// block would tax every orient on an instance that never uses due dates.
	agenda, err := s.Agenda(ctx, agendaDefaultDays)
	if err != nil {
		return dto.GlobalContext{}, err
	}
	if len(agenda.Overdue)+len(agenda.Upcoming) > 0 {
		out.Agenda = &agenda
	}
	for _, p := range projects {
		proj := dto.ToProject(p)
		if v == VerbosityCompact {
			// Instructions are working-in-a-project material, read on the per-project
			// orient; repeating every project's here dominated the global payload.
			proj.Instructions = ""
		}
		out.Projects = append(out.Projects, dto.ProjectOverview{
			Project:  proj,
			Counts:   counts[p.ID],
			TopItems: topByProject[p.ID],
		})
	}
	s.cache.set(key, out)
	return out, nil
}

// ItemCountsByProject returns item counts per status for every project
// (non-deleted items, reference items excluded) — the numbers on a project
// board card and in the global context.
func (s *Service) ItemCountsByProject(ctx context.Context) (map[uuid.UUID]map[string]int, error) {
	rows, err := s.St.CountItemsByStatus(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]map[string]int)
	for _, row := range rows {
		m := out[row.ProjectID]
		if m == nil {
			m = make(map[string]int)
			out[row.ProjectID] = m
		}
		m[row.Status] = int(row.N)
	}
	return out, nil
}

// ErrNotFound is returned when a lookup misses (mapped to 404 by handlers).
var ErrNotFound = pgx.ErrNoRows

// ErrConflict is returned when an optimistic-concurrency check fails — the item
// was modified since the caller read it (mapped to 409 by handlers).
var ErrConflict = errors.New("version conflict: item was modified since you read it")

// SearchSmart runs the full search over items and activity, blending lexical
// (FTS) and semantic (vector) recall with reciprocal-rank fusion — so a weak
// lexical hit no longer masks a conceptually better semantic match, and
// decision/progress logs are semantically searchable too. When no blended tier
// matches anything, items fall back to trigram for typos/fragments. The
// semantic tier is skipped (with a log) when embeddings aren't configured or
// the embedding call fails, so search degrades cleanly to lexical-only — and
// when it degrades (the query earned an embedding that did not arrive), the
// returned SearchInfo says so, so the caller is never handed keyword-only
// results that look like the full blend.
// minSemanticQueryLen is the shortest query (in runes, after trimming) worth
// embedding. Below it a query is a keystroke fragment ("j", "jo") that can't
// carry meaning — embedding it just burns the ~1.4s OpenAI round-trip on a
// zero-result path. Lexical (FTS/trigram) still runs. Tunable via
// FLIGHTDECK_MIN_SEMANTIC_QUERY_LEN.
var minSemanticQueryLen = int(envFloat("FLIGHTDECK_MIN_SEMANTIC_QUERY_LEN", 3))

// lazySemanticMinFTS is the lexical-recall bar above which semantic search is
// skipped entirely: if plain FTS already returned this many items, the query is
// well-served lexically and the embedding (and its latency) is pure waste. Only
// thin lexical recall pays for semantic. Tunable via
// FLIGHTDECK_LAZY_SEMANTIC_MIN_FTS.
var lazySemanticMinFTS = int(envFloat("FLIGHTDECK_LAZY_SEMANTIC_MIN_FTS", 5))

// embedTimeout bounds the live query-embedding call so a slow OpenAI response
// can't hold a search request open; on timeout search returns lexical results.
// Tunable via FLIGHTDECK_EMBED_TIMEOUT_MS.
var embedTimeout = time.Duration(envFloat("FLIGHTDECK_EMBED_TIMEOUT_MS", 800)) * time.Millisecond

// embedColdTimeout is the longer wait granted to the first query embed after an
// idle spell (see embedColdAfter). A cold call pays connection setup on top of
// the API's own latency and was landing just past embedTimeout, which silently
// turned the first search of most sessions into a keyword-only search
// (flightdeck-118). Waiting a little longer once is the better trade for a
// caller checking "is this already filed". Never shorter than embedTimeout;
// set it equal to FLIGHTDECK_EMBED_TIMEOUT_MS to switch the allowance off.
// Tunable via FLIGHTDECK_EMBED_COLD_TIMEOUT_MS.
var embedColdTimeout = time.Duration(envFloat("FLIGHTDECK_EMBED_COLD_TIMEOUT_MS", 2000)) * time.Millisecond

// embedColdAfter is how long the embedding client must have been unused for
// the next query embed to count as cold. Tunable via
// FLIGHTDECK_EMBED_COLD_AFTER_S.
var embedColdAfter = time.Duration(envFloat("FLIGHTDECK_EMBED_COLD_AFTER_S", 60)) * time.Second

// embedBackgroundTimeout bounds a query embed that outlived the search that
// asked for it: the call is left to finish so its vector lands in the cache and
// the same query, repeated, gets semantic recall without a second API call.
const embedBackgroundTimeout = 20 * time.Second

// Why the semantic tier was skipped for a query that had earned it.
const (
	SemanticSkippedTimeout = "timeout" // the embedding call missed its deadline
	SemanticSkippedError   = "error"   // the embedding call failed outright
)

// SearchInfo is what a search can say about itself beyond its rows.
type SearchInfo struct {
	// SemanticSkipped is non-empty when the query qualified for semantic
	// recall but its embedding was unavailable, so the results are keyword-only
	// (one of the SemanticSkipped* reasons). Empty when semantic ran, and when
	// it was not attempted by design: embeddings not configured, a query
	// shorter than the semantic minimum, or lexical recall already rich.
	SemanticSkipped string
}

// Notices renders the info as the caller-facing lines a search response
// carries (nil when there is nothing to say).
func (i SearchInfo) Notices() []string {
	switch i.SemanticSkipped {
	case SemanticSkippedTimeout:
		return []string{"Semantic (meaning-based) recall was skipped for this search: the query embedding did not arrive in time. These results are keyword-only, so finding nothing here is weaker evidence that nothing is filed. The embedding is finishing in the background; repeat the same query to get the blended results."}
	case SemanticSkippedError:
		return []string{"Semantic (meaning-based) recall was skipped for this search: the embedding call failed. These results are keyword-only, so finding nothing here is weaker evidence that nothing is filed; try other wording or retry later."}
	}
	return nil
}

func (s *Service) SearchSmart(ctx context.Context, q string, projectID pgtype.UUID, typ *string, lim *int32, itemMax, actMax int) ([]dto.Item, []dto.Activity, SearchInfo, error) {
	items, acts, tiers, err := s.searchSmart(ctx, q, projectID, typ, lim, itemMax, actMax)
	if err != nil {
		return nil, nil, SearchInfo{}, err
	}
	s.logSearch(ctx, auth.Actor(ctx), q, tiers, len(acts), len(items))
	return items, acts, SearchInfo{SemanticSkipped: tiers.semanticSkipped}, nil
}

// SearchTiers is the per-tier accounting of one search — what SearchSmart
// logs to search_log, exposed for the `search-eval` replay.
type SearchTiers struct {
	FTS, FTSAny, Semantic, Trigram int
	// BestSemanticDistance is the nearest cosine distance seen, ceiling or
	// not; nil when the query was not embedded.
	BestSemanticDistance *float64
}

// SearchEval runs the full search without writing a search_log row, so a
// replay of past queries measures the engine instead of polluting the log it
// is measured from.
func (s *Service) SearchEval(ctx context.Context, q string, itemMax, actMax int) ([]dto.Item, []dto.Activity, SearchTiers, error) {
	items, acts, t, err := s.searchSmart(ctx, q, pgtype.UUID{}, nil, nil, itemMax, actMax)
	return items, acts, SearchTiers{FTS: t.fts, FTSAny: t.ftsAny, Semantic: t.semantic, Trigram: t.trigram, BestSemanticDistance: t.bestSemantic}, err
}

func (s *Service) searchSmart(ctx context.Context, q string, projectID pgtype.UUID, typ *string, lim *int32, itemMax, actMax int) ([]dto.Item, []dto.Activity, tierHits, error) {
	// Record which recall path set this query's latency, so the win from lazy
	// semantic + the Redis cache is measurable rather than assumed.
	start := time.Now()
	path := "lexical"
	defer func() { metrics.Search(path, time.Since(start)) }()

	// Phase 1: lexical (FTS) on both surfaces, concurrently. These are ~10ms
	// Postgres reads and gate whether the expensive embed is worth doing.
	var itemFTS []store.SearchItemsRow
	var actFTS []store.SearchActivityRow
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		r, err := s.St.SearchItems(gctx, store.SearchItemsParams{Q: q, ProjectID: projectID, Type: typ, Lim: lim})
		itemFTS = r
		return err
	})
	g.Go(func() error {
		r, err := s.St.SearchActivity(gctx, store.SearchActivityParams{Q: q, ProjectID: projectID})
		actFTS = r
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, nil, tierHits{}, err
	}

	// Phase 2: embed only when semantic recall can actually help — the query is
	// long enough to mean something and lexical came up thin. Shared by both
	// semantic tiers, and served from the Redis cache when we've seen it before.
	var qvec *pgvec.Vector
	var semanticSkipped string
	if s.wantSemantic(q, len(itemFTS)) {
		var cached bool
		qvec, cached, semanticSkipped = s.embedQuery(ctx, q)
		switch {
		case cached:
			path = "cache"
		case semanticSkipped != "":
			path = "degraded"
		default:
			path = "embed"
		}
	}

	// Phase 3: finalize both surfaces concurrently (semantic query + RRF merge,
	// plus the trigram fallback for items when lexical+semantic both whiff).
	var (
		items []dto.Item
		tiers tierHits
		acts  []dto.Activity
	)
	g2, g2ctx := errgroup.WithContext(ctx)
	g2.Go(func() error {
		var err error
		items, tiers, err = s.finalizeItems(g2ctx, q, itemFTS, qvec, projectID, typ, lim, itemMax)
		return err
	})
	g2.Go(func() error {
		var err error
		acts, err = s.finalizeActivity(g2ctx, actFTS, qvec, projectID, actMax)
		return err
	})
	if err := g2.Wait(); err != nil {
		return nil, nil, tierHits{}, err
	}
	tiers.semanticSkipped = semanticSkipped
	return items, acts, tiers, nil
}

// wantSemantic decides whether a query earns the embedding round-trip: it must
// be embeddable at all, longer than a keystroke fragment, and not already
// well-answered by lexical search.
func (s *Service) wantSemantic(q string, ftsHits int) bool {
	if !s.emb.Enabled() {
		return false
	}
	if utf8.RuneCountInString(strings.TrimSpace(q)) < minSemanticQueryLen {
		return false
	}
	return ftsHits < lazySemanticMinFTS
}

// embedQuery returns the query vector, whether it was served from the cache
// (a hit skips the OpenAI round-trip), and — when no vector could be had — why
// (a SemanticSkipped* reason). Best-effort throughout: a failure yields a nil
// vector and the caller falls back to lexical-only search, but never silently.
//
// The live embed runs detached from the request: the search waits for it only
// up to its deadline (embedTimeout, or embedColdTimeout for the first call
// after an idle spell), and a call that misses the deadline is left to finish
// and fill the cache instead of being cancelled. So a query that timed out is
// a cache hit when repeated, and a repeat that arrives while the first call is
// still in flight joins it rather than paying for a second one.
func (s *Service) embedQuery(ctx context.Context, q string) (*pgvec.Vector, bool, string) {
	if vec, ok := s.vcache.get(ctx, q); ok {
		v := pgvec.New(vec)
		return &v, true, ""
	}
	wait := embedTimeout
	cold := s.emb.IdleFor() > embedColdAfter
	if cold && embedColdTimeout > wait {
		wait = embedColdTimeout
	}
	ch := s.embSF.DoChan(q, func() (any, error) {
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), embedBackgroundTimeout)
		defer cancel()
		vecs, tm, err := s.emb.EmbedTimed(bctx, []string{q})
		// One line per live query embed, never the query text: this is what
		// attributes a slow call to DNS, connect, TLS or the API's first byte.
		if err != nil {
			log.Printf("search: query embed failed (cold=%t %s): %v", cold, tm, err)
			return nil, err
		}
		log.Printf("search: query embed ok (cold=%t %s)", cold, tm)
		if len(vecs) != 1 || len(vecs[0]) == 0 {
			return nil, fmt.Errorf("embed: expected 1 vector, got %d", len(vecs))
		}
		s.vcache.set(bctx, q, vecs[0])
		return vecs[0], nil
	})
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, false, SemanticSkippedError
		}
		v := pgvec.New(r.Val.([]float32))
		return &v, false, ""
	case <-timer.C:
		log.Printf("search: query embed missed the %s deadline (cold=%t); lexical-only for this search, embed continues in the background", wait, cold)
		return nil, false, SemanticSkippedTimeout
	case <-ctx.Done():
		return nil, false, SemanticSkippedTimeout
	}
}

// tierHits counts how many results each recall tier contributed to a search —
// the raw material for tuning search from observed behavior. ftsAny counts
// only rows the any-term tier added beyond AND-FTS; bestSemantic is the
// nearest cosine distance seen (ceiling or not), nil when nothing was embedded.
type tierHits struct {
	fts, ftsAny, semantic, trigram int
	bestSemantic                   *float64
	// semanticSkipped is a SemanticSkipped* reason when the query earned an
	// embedding that could not be had; empty otherwise.
	semanticSkipped string
}

// ftsAnyMinFTS is the AND-FTS recall below which the any-term tier runs: with
// this many exact matches already in hand, loosening the query only adds
// noise. Tunable via FLIGHTDECK_FTS_ANY_MIN_FTS.
var ftsAnyMinFTS = int(envFloat("FLIGHTDECK_FTS_ANY_MIN_FTS", 5))

// ftsAnyMinCoverage is the fraction of a query's lexemes a row must match to
// clear the any-term tier. A prod replay (2026-10-03) showed a bare OR
// recovering real hits for about half the AND misses but also returning
// confident noise for never-filed topics on one shared word; the floor is what
// separates the two. Tunable via FLIGHTDECK_FTS_ANY_MIN_COVERAGE.
var ftsAnyMinCoverage = envFloat("FLIGHTDECK_FTS_ANY_MIN_COVERAGE", 0.5)

// trigramMaxTokens caps the trigram fallback to short queries. Trigram
// compares the whole query string to titles, so on a multi-word natural-
// language query it can neither fire usefully nor fail quietly; it exists for
// typos and ref fragments.
const trigramMaxTokens = 2

// semanticMaxDistance is the cosine-distance ceiling (0=identical, 2=opposite)
// for a vector hit to count as relevant. Beyond it semantic contributes nothing
// rather than surfacing the merely-least-distant row. Tunable via
// FLIGHTDECK_SEMANTIC_MAX_DISTANCE.
var semanticMaxDistance = envFloat("FLIGHTDECK_SEMANTIC_MAX_DISTANCE", 0.6)

// finalizeItems augments the already-fetched item FTS rows with semantic recall
// (when a query vector is present) via RRF, falling back to trigram fuzzy match
// only when lexical and semantic both return nothing.
func (s *Service) finalizeItems(ctx context.Context, q string, fts []store.SearchItemsRow, qvec *pgvec.Vector, projectID pgtype.UUID, typ *string, lim *int32, maxBody int) ([]dto.Item, tierHits, error) {
	var tiers tierHits
	tiers.fts = len(fts)

	// Any-term tier: when exact (AND) lexical recall is thin and the query has
	// at least two lexemes, admit rows matching most of them. For 3+ lexemes a
	// single shared word is never enough (min_matched 2), whatever the floor.
	var anyItems []dto.Item
	if len(fts) < ftsAnyMinFTS {
		lexemes, err := s.St.CountQueryLexemes(ctx, q)
		if err != nil {
			log.Printf("count query lexemes (skipping any-term tier): %v", err)
		} else if lexemes >= 2 {
			minMatched := int32(1)
			if lexemes >= 3 {
				minMatched = 2
			}
			rows, err := s.St.SearchItemsAny(ctx, store.SearchItemsAnyParams{
				Q: q, ProjectID: projectID, Type: typ, Lim: lim,
				MinMatched: minMatched, MinCoverage: ftsAnyMinCoverage,
			})
			if err != nil {
				log.Printf("any-term item search (continuing without it): %v", err)
			} else {
				anyItems = dto.ToAnyItemsTrunc(rows, maxBody)
				exact := make(map[uuid.UUID]bool, len(fts))
				for _, r := range fts {
					exact[r.ID] = true
				}
				for _, r := range rows {
					if !exact[r.ID] {
						tiers.ftsAny++
					}
				}
			}
		}
	}

	var sem []dto.Item
	if qvec != nil {
		if d, err := s.St.BestItemSemanticDistance(ctx, store.BestItemSemanticDistanceParams{
			QueryEmbedding: *qvec, ProjectID: projectID, Type: typ,
		}); err != nil {
			log.Printf("best semantic distance (skipping): %v", err)
		} else {
			tiers.bestSemantic = &d
		}
		rows, err := s.St.SearchItemsSemantic(ctx, store.SearchItemsSemanticParams{
			QueryEmbedding: *qvec,
			ProjectID:      projectID,
			Type:           typ,
			MaxDistance:    semanticMaxDistance,
			Lim:            lim,
		})
		if err != nil {
			// Semantic is best-effort: a vector-search hiccup must not break search.
			log.Printf("semantic item search (continuing lexical-only): %v", err)
		} else {
			sem = dto.ToSemanticItemsTrunc(rows, maxBody)
			tiers.semantic = len(sem)
		}
	}
	merged := rrfMerge(func(it dto.Item) string { return it.ID }, dto.ToSearchItemsTrunc(fts, maxBody), anyItems, sem)
	if len(merged) > 0 {
		return capLen(merged, lim), tiers, nil
	}
	if len(strings.Fields(q)) > trigramMaxTokens {
		return nil, tiers, nil
	}
	fz, err := s.St.SearchItemsFuzzy(ctx, store.SearchItemsFuzzyParams{Q: q, ProjectID: projectID, Type: typ, Lim: lim})
	if err != nil {
		return nil, tiers, err
	}
	tiers.trigram = len(fz)
	return dto.ToFuzzyItemsTrunc(fz, maxBody), tiers, nil
}

// finalizeActivity augments the already-fetched activity FTS rows with semantic
// recall (when a query vector is present) via RRF.
func (s *Service) finalizeActivity(ctx context.Context, fts []store.SearchActivityRow, qvec *pgvec.Vector, projectID pgtype.UUID, maxBody int) ([]dto.Activity, error) {
	var sem []dto.Activity
	if qvec != nil {
		rows, err := s.St.SearchActivitySemantic(ctx, store.SearchActivitySemanticParams{
			QueryEmbedding: *qvec,
			ProjectID:      projectID,
			MaxDistance:    semanticMaxDistance,
		})
		if err != nil {
			log.Printf("semantic activity search (continuing lexical-only): %v", err)
		} else {
			sem = dto.ToSemanticActivitiesTrunc(rows, maxBody)
		}
	}
	return rrfMerge(func(a dto.Activity) string { return a.ID }, dto.ToSearchActivitiesTrunc(fts, maxBody), sem), nil
}

// rrfMerge blends ranked result lists with reciprocal-rank fusion: each row
// scores sum(1/(60+rank)) across the lists it appears in, deduplicated by key.
// A row ranked well by both lexical and semantic beats one ranked by either
// alone; 60 is the standard RRF damping constant.
func rrfMerge[T any](key func(T) string, lists ...[]T) []T {
	type scored struct {
		val   T
		score float64
		seen  int // insertion order, for a stable tie-break
	}
	byKey := make(map[string]*scored)
	var order []*scored
	for _, list := range lists {
		for rank, v := range list {
			k := key(v)
			sc, ok := byKey[k]
			if !ok {
				sc = &scored{val: v, seen: len(order)}
				byKey[k] = sc
				order = append(order, sc)
			}
			sc.score += 1.0 / float64(60+rank)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].score > order[j].score })
	out := make([]T, len(order))
	for i, sc := range order {
		out[i] = sc.val
	}
	return out
}

// capLen trims a merged result list to the caller's limit (default 25), since
// fusing two capped lists can exceed it.
func capLen[T any](list []T, lim *int32) []T {
	max := 25
	if lim != nil && *lim > 0 {
		max = int(*lim)
	}
	if len(list) > max {
		return list[:max]
	}
	return list
}

// BulkCreateItems creates several items in a SINGLE transaction (each with its
// activity + outbox event + idempotency check). Atomic: if any item fails the
// whole batch rolls back and no items are created, rather than leaving a partial
// commit. One round trip instead of N.
func (s *Service) BulkCreateItems(ctx context.Context, ps []store.CreateItemParams, actor string) ([]store.Item, error) {
	out := make([]store.Item, 0, len(ps))
	err := s.St.WithTx(ctx, func(q *store.Queries) error {
		out = out[:0] // reset in case the tx body ever re-runs
		for _, p := range ps {
			item, err := s.createItemTx(ctx, q, p, actor)
			if err != nil {
				return err
			}
			out = append(out, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.cache.clear()
	return out, nil
}
