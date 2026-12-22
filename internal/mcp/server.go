// Package mcp exposes the flightdeck store over a streamable-HTTP MCP server.
// The tools are thin wrappers over the same store/service layer the HTTP API
// uses — this is the agent contract, and the write tools are what keep the data
// fresh as a side effect of agents doing work.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"flightdeck/internal/auth"
	"flightdeck/internal/dto"
	"flightdeck/internal/metrics"
	"flightdeck/internal/service"
	"flightdeck/internal/store"
	"flightdeck/internal/update"
)

type handlers struct {
	st  *store.Store
	svc *service.Service
	// upd answers "is a newer flightdeck released"; its notice rides along on
	// the orient calls so whichever agent session touches the instance first
	// sees the upgrade prompt. Nil (disabled) is fine.
	upd *update.Checker
	// toolNames is every registered tool, collected by addTool so usage_report
	// can flag registered-but-never-called tools.
	toolNames []string
	// nudged remembers which MCP sessions have already received the
	// record_context_impact nudge, so it rides on exactly one write per
	// session; oriented remembers which sessions have called an orient tool,
	// so a session's first write can be told it skipped orientation.
	nudged   sessionSet
	oriented sessionSet
}

// sessionSet is a bounded set of MCP session ids. Past sessionSetMax entries
// it resets wholesale: a repeat nudge on a very old session is harmless.
type sessionSet struct {
	m sync.Map
	n atomic.Int64
}

const sessionSetMax = 10000

// add inserts the session and reports whether it was new. The empty
// (REST-style, sessionless) id is never a member.
func (s *sessionSet) add(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if _, loaded := s.m.LoadOrStore(sessionID, struct{}{}); loaded {
		return false
	}
	if s.n.Add(1) > sessionSetMax {
		s.m.Range(func(k, _ any) bool { s.m.Delete(k); return true })
		s.n.Store(0)
	}
	return true
}

func (s *sessionSet) has(sessionID string) bool {
	_, ok := s.m.Load(sessionID)
	return ok
}

// impactNudge is appended as a second content block to the first successful
// write of each MCP session. One sentence: the agent is mid-task and has
// already paid for the write it asked for.
const impactNudge = "flightdeck: before this session ends, call record_context_impact once (effect helpful|neutral|harmful; neutral is a valid answer; session_id defaults to this session)."

// orientNudge rides with impactNudge when the session's first write arrives
// before any orient call: the agent is working on a project whose context it
// has not read. %s is a get_project_context(slug) hint when the write named a
// project, else get_global_context.
const orientNudge = "flightdeck: this session wrote before reading project context — call %s now so your work builds on what is already recorded (summary, open items, recent decisions)."

// writeTools are the tools whose first successful call in a session carries
// the impact nudge — the same set usage_report counts as writes.
var writeTools = map[string]bool{
	"create_item": true, "create_items": true, "update_item": true, "complete_item": true,
	"log_activity": true, "update_project_summary": true, "set_project_instructions": true,
	"create_project": true, "update_project": true, "archive_project": true, "link_items": true, "unlink_items": true,
	"add_item_ref": true,
}

// orientTools are the calls that count as orientation — the same pair
// usage_report's sessions block counts.
var orientTools = map[string]bool{"get_project_context": true, "get_global_context": true}

// orientHint names the orient call for a write's project. Write inputs are
// not one type, so it reads the marshaled input for a top-level "project" or
// "slug" string (create_items carries its projects per item: the first wins).
func orientHint(in any) string {
	b, err := json.Marshal(in)
	if err != nil {
		return "get_global_context"
	}
	var m struct {
		Project string `json:"project"`
		Slug    string `json:"slug"`
		Items   []struct {
			Project string `json:"project"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return "get_global_context"
	}
	slug := m.Project
	if slug == "" {
		slug = m.Slug
	}
	if slug == "" && len(m.Items) > 0 {
		slug = m.Items[0].Project
	}
	if slug == "" {
		return "get_global_context"
	}
	return fmt.Sprintf("get_project_context(%q)", slug)
}

// addTool registers a tool and records its name in h.toolNames.
//
// Handlers return a plain DTO which is marshaled into a single TextContent
// block. Returning it as the SDK's typed Out would emit the same JSON twice —
// once as structuredContent and again as the spec-suggested text copy — and
// hang a generated output schema on every tools/list entry. Skipping both
// halves the payload of every tool result (usage_report showed
// get_global_context averaging 85 KB) and keeps the manifest lean; the text
// JSON is all an agent reads anyway.
func addTool[In, Out any](h *handlers, s *mcpsdk.Server, t *mcpsdk.Tool, fn func(context.Context, *mcpsdk.CallToolRequest, In) (Out, error)) {
	mcpsdk.AddTool(s, t, func(ctx context.Context, req *mcpsdk.CallToolRequest, in In) (*mcpsdk.CallToolResult, any, error) {
		out, err := fn(ctx, req, in)
		if err != nil {
			return nil, nil, err
		}
		b, err := json.Marshal(out)
		if err != nil {
			return nil, nil, err
		}
		content := []mcpsdk.Content{&mcpsdk.TextContent{Text: string(b)}}
		sid := service.SessionID(ctx)
		if orientTools[t.Name] {
			h.oriented.add(sid)
		}
		if writeTools[t.Name] && h.nudged.add(sid) {
			content = append(content, &mcpsdk.TextContent{Text: impactNudge})
			if sid != "" && !h.oriented.has(sid) {
				content = append(content, &mcpsdk.TextContent{Text: fmt.Sprintf(orientNudge, orientHint(in))})
			}
		}
		return &mcpsdk.CallToolResult{Content: content}, nil, nil
	})
	h.toolNames = append(h.toolNames, t.Name)
}

// Instructions is the client-agnostic agent contract, sent in the initialize
// response so every MCP client — not only one with a hand-written CLAUDE.md —
// learns the orient → work → log loop that keeps the store fresh. Kept under
// 700 characters: it rides on every session start.
const Instructions = "Orient before your first write: get_project_context(slug) (get_global_context across projects; list_projects finds slugs). " +
	"Flightdeck is shared project memory: what each one is, what's open, what was decided and why. " +
	"Keep it fresh: create_item for new tasks/bugs/ideas, update_item to move status, log_activity for decisions and progress, with the why. " +
	"List, search and write replies are lean; get_item(ref) has the whole item. " +
	"Search before filing what may exist. Dated work gets due_at (see get_agenda). " +
	"Durable facts go in type=reference items, not the summary; summaries describe state. " +
	"Before you finish, call record_context_impact once: did the context help, hurt, or neither? neutral is valid."

// NewHandler builds the MCP server, registers all tools, and returns an
// http.Handler serving the streamable-HTTP transport (mount it at /mcp).
func NewHandler(st *store.Store, svc *service.Service, version string, upd *update.Checker) http.Handler {
	return newHandler(st, svc, version, upd, nil)
}

// NewPublicHandler is the variant mounted behind the public hostname. The
// SDK's DNS-rebinding guard (403 when a loopback listener sees a non-local
// Host) is off here: the public mux is only reached when the Host header is
// the configured public hostname, which is a stricter allow-list, and a
// single-host install has its tunnel talking to 127.0.0.1 with exactly that
// Host.
func NewPublicHandler(st *store.Store, svc *service.Service, version string, upd *update.Checker) http.Handler {
	return newHandler(st, svc, version, upd, &mcpsdk.StreamableHTTPOptions{DisableLocalhostProtection: true})
}

func newHandler(st *store.Store, svc *service.Service, version string, upd *update.Checker, opts *mcpsdk.StreamableHTTPOptions) http.Handler {
	h := &handlers{st: st, svc: svc, upd: upd}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "flightdeck",
		Version: version,
	}, &mcpsdk.ServerOptions{Instructions: Instructions})
	h.register(server)
	server.AddReceivingMiddleware(metricsMiddleware)
	server.AddReceivingMiddleware(h.usageMiddleware)
	return mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, opts)
}

// metricsMiddleware records per-tool RED metrics for every tools/call.
func metricsMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		name := "unknown"
		if p, ok := req.GetParams().(*mcpsdk.CallToolParamsRaw); ok {
			name = p.Name
		}
		start := time.Now()
		res, err := next(ctx, method, req)
		metrics.MCP(name, err == nil, time.Since(start))
		return res, err
	}
}

// usageMiddleware records every tools/call into the tool_calls analytics table:
// which tool, by whom, against which project, with what args, how long it took,
// and how big the result was (the token-cost proxy). Best-effort by design —
// RecordToolCall swallows its own failures.
func (h *handlers) usageMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		// Tag the ctx with the transport session so every telemetry row below
		// (this call, any search it runs) can be grouped back into one session.
		if ss, ok := req.GetSession().(*mcpsdk.ServerSession); ok {
			ctx = service.WithSessionID(ctx, ss.ID())
		}
		call := service.ToolCall{Tool: "unknown", Actor: auth.Actor(ctx), SessionID: service.SessionID(ctx)}
		if p, ok := req.GetParams().(*mcpsdk.CallToolParamsRaw); ok {
			call.Tool = p.Name
			call.Args = p.Arguments
			// Shallow-probe the args for the project slug most tools carry.
			var probe struct {
				Project string `json:"project"`
				Slug    string `json:"slug"`
			}
			_ = json.Unmarshal(p.Arguments, &probe)
			if call.Project = probe.Project; call.Project == "" {
				call.Project = probe.Slug
			}
		}
		start := time.Now()
		res, err := next(ctx, method, req)
		call.Duration = time.Since(start)
		call.OK = err == nil
		if err != nil {
			call.Err = err.Error()
		} else if b, merr := json.Marshal(res); merr == nil {
			call.ResultBytes = len(b)
		}
		h.svc.RecordToolCall(ctx, call)
		return res, err
	}
}

func ptr[T any](v T) *T { return &v }

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func optStr(p *string) *string {
	if p == nil || *p == "" {
		return nil
	}
	return p
}

func metaJSON(m map[string]any) json.RawMessage {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

func criteriaJSON(cs []criterionIn) json.RawMessage {
	if len(cs) == 0 {
		return nil
	}
	b, err := json.Marshal(cs)
	if err != nil {
		return nil
	}
	return b
}

func (h *handlers) resolveProject(ctx context.Context, slug string) (uuid.UUID, error) {
	p, err := h.st.GetProjectBySlug(ctx, slug)
	if err != nil {
		return uuid.Nil, fmt.Errorf("project %q not found", slug)
	}
	return p.ID, nil
}

// optProject resolves an optional project-slug filter; absent or empty means
// no filter.
func (h *handlers) optProject(ctx context.Context, slug *string) (pgtype.UUID, error) {
	if slug == nil || *slug == "" {
		return pgtype.UUID{}, nil
	}
	id, err := h.resolveProject(ctx, *slug)
	if err != nil {
		return pgtype.UUID{}, err
	}
	return store.PgUUID(id), nil
}

// resolveItemRef accepts either an item UUID or a short handle (e.g. "finforge-42")
// and returns the item's UUID — so an agent can pass whichever it has on hand.
func (h *handlers) resolveItemRef(ctx context.Context, ref string) (uuid.UUID, error) {
	if id, err := uuid.Parse(ref); err == nil {
		return id, nil
	}
	item, err := h.st.GetItemByRef(ctx, ref)
	if err != nil {
		return uuid.Nil, fmt.Errorf("no item with id or ref %q", ref)
	}
	return item.ID, nil
}

// verbosityOf resolves the optional verbosity arg; agents default to compact
// (truncated bodies) for token economy.
func verbosityOf(p *string) service.Verbosity {
	if p != nil && *p == string(service.VerbosityFull) {
		return service.VerbosityFull
	}
	return service.VerbosityCompact
}

// verbosityBrief is list_items' titles-only verbosity. Tools that do not know
// it treat it as compact (verbosityOf), so it is safe to send anywhere.
const verbosityBrief = "brief"

// --- tool I/O types ---

type listProjectsIn struct {
	Status    *string `json:"status,omitempty" jsonschema:"filter by status: idea|backlog|in_progress|blocked|paused|done|archived, or active (= in_progress or blocked). Absent = all but archived"`
	Domain    *string `json:"domain,omitempty" jsonschema:"filter by domain: life|school|work (absent = all)"`
	Verbosity *string `json:"verbosity,omitempty" jsonschema:"compact (default: slug, name, status, parent, aliases, first summary sentence) | full (every field incl. instructions)"`
}
type projectsOut struct {
	Projects []dto.Project `json:"projects"`
}
type projectBriefsOut struct {
	Projects []dto.ProjectBrief `json:"projects"`
}

type slugIn struct {
	Slug      string  `json:"slug" jsonschema:"project slug, e.g. finforge"`
	Verbosity *string `json:"verbosity,omitempty" jsonschema:"compact (default; item/activity bodies truncated for token economy) | full (untruncated)"`
}

type globalIn struct {
	Domain    *string `json:"domain,omitempty" jsonschema:"limit the map to one domain: life|school|work (absent = all domains)"`
	Verbosity *string `json:"verbosity,omitempty" jsonschema:"compact (default) | full (adds each project's instructions)"`
}

type searchIn struct {
	Query     string  `json:"query" jsonschema:"full-text query over items and activity"`
	Project   *string `json:"project,omitempty" jsonschema:"limit to a project slug"`
	Type      *string `json:"type,omitempty" jsonschema:"limit items to a type: task|bug|idea|note|reference"`
	Limit     *int    `json:"limit,omitempty" jsonschema:"max item matches (default 25)"`
	Verbosity *string `json:"verbosity,omitempty" jsonschema:"compact (default: lean rows, bodies truncated, acceptance checklist as counts, activity without uuids) | full (whole records, untruncated)"`
}

type listItemsIn struct {
	Project      *string `json:"project,omitempty" jsonschema:"project slug"`
	Status       *string `json:"status,omitempty" jsonschema:"backlog|todo|in_progress|blocked|done|wontfix"`
	Type         *string `json:"type,omitempty" jsonschema:"task|bug|idea|note|reference"`
	Assignee     *string `json:"assignee,omitempty"`
	Tag          *string `json:"tag,omitempty" jsonschema:"single tag to filter by"`
	UpdatedSince *string `json:"updated_since,omitempty" jsonschema:"RFC3339 timestamp"`
	DueBefore    *string `json:"due_before,omitempty" jsonschema:"only dated items due on or before this (RFC3339 or YYYY-MM-DD)"`
	Limit        *int    `json:"limit,omitempty" jsonschema:"page size (default 50, max 500)"`
	Cursor       *int    `json:"cursor,omitempty" jsonschema:"offset cursor from a prior page's next_offset"`
	Verbosity    *string `json:"verbosity,omitempty" jsonschema:"compact (default: lean rows, bodies truncated, acceptance checklist as counts) | brief (titles only: ref, title, status, priority, type, tags, due_at) | full (whole records, untruncated)"`
}

type getItemIn struct {
	ID string `json:"id" jsonschema:"item UUID or short ref (e.g. finforge-42)"`
}

// criterionIn is one definition-of-done checklist entry.
type criterionIn struct {
	Text string `json:"text"`
	Done bool   `json:"done,omitempty"`
}

type createItemIn struct {
	Project            string         `json:"project" jsonschema:"project slug to create the item under"`
	Type               *string        `json:"type,omitempty" jsonschema:"task|bug|idea|note|reference (default task; reference = durable facts (specs, account/vehicle details, dossiers), not work)"`
	Title              string         `json:"title"`
	Body               *string        `json:"body,omitempty"`
	Priority           *string        `json:"priority,omitempty" jsonschema:"low|med|high|urgent (default med)"`
	Status             *string        `json:"status,omitempty" jsonschema:"backlog|todo|in_progress|blocked|done|wontfix"`
	Tags               []string       `json:"tags,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
	IdempotencyKey     *string        `json:"idempotency_key,omitempty" jsonschema:"supply a stable key to make creation safe to retry — a prior item with the same key is returned instead of duplicated"`
	AcceptanceCriteria []criterionIn  `json:"acceptance_criteria,omitempty" jsonschema:"definition-of-done checklist: the contract to satisfy before marking done"`
	DueAt              *string        `json:"due_at,omitempty" jsonschema:"when this must be done: RFC3339 or YYYY-MM-DD (a bare date means end of that day); dated items appear on get_agenda"`
	Recur              *string        `json:"recur,omitempty" jsonschema:"recurrence rule: an interval P<n>D|W|M|Y (e.g. P1Y, P6M, P10D) applied to due_at when the item is completed, or free text an agent interprets (e.g. 'at 72,900 mi'); completing the item spawns its successor"`
}

type updateItemIn struct {
	ID                 string         `json:"id" jsonschema:"item UUID or short ref (e.g. finforge-42)"`
	Title              *string        `json:"title,omitempty" jsonschema:"new title (e.g. to fix a typo)"`
	Type               *string        `json:"type,omitempty" jsonschema:"reclassify: task|bug|idea|note|reference (reference = durable facts, not work)"`
	Status             *string        `json:"status,omitempty"`
	Priority           *string        `json:"priority,omitempty"`
	Assignee           *string        `json:"assignee,omitempty" jsonschema:"empty string clears the assignee"`
	Body               *string        `json:"body,omitempty" jsonschema:"empty string clears the body"`
	Tags               []string       `json:"tags,omitempty"`
	Position           *float64       `json:"position,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
	AcceptanceCriteria []criterionIn  `json:"acceptance_criteria,omitempty" jsonschema:"replace the definition-of-done checklist (e.g. to tick criteria done)"`
	DueAt              *string        `json:"due_at,omitempty" jsonschema:"RFC3339 or YYYY-MM-DD; an empty string clears the due date"`
	ExpectedVersion    *int           `json:"expected_version,omitempty" jsonschema:"optimistic lock: the version you read; the update is rejected with a conflict if the item changed since"`
	Recur              *string        `json:"recur,omitempty" jsonschema:"recurrence rule (interval P<n>D|W|M|Y or free text); empty string clears it. Moving a recurring item to done spawns its successor (returned as 'spawned')"`
}

type agendaIn struct {
	Days *int `json:"days,omitempty" jsonschema:"horizon in days (default 7, max 90)"`
}

// ackVerbosity is the verbosity argument of the write tools. It is a separate
// embedded field, not part of createItemIn, so create_items takes it once for
// the batch instead of once per item.
type ackVerbosity struct {
	Verbosity *string `json:"verbosity,omitempty" jsonschema:"compact (default: an acknowledgement without the text you sent) | full (the whole stored record)"`
}

// full reports whether the caller asked for the whole stored record.
func (v ackVerbosity) full() bool {
	return verbosityOf(v.Verbosity) == service.VerbosityFull
}

type createItemToolIn struct {
	createItemIn
	ackVerbosity
}

type updateItemToolIn struct {
	updateItemIn
	ackVerbosity
}

type createItemsIn struct {
	Items []createItemIn `json:"items" jsonschema:"items to create in one call"`
	ackVerbosity
}
type createItemsOut struct {
	Items []dto.Item `json:"items"`
}
type createItemsAckOut struct {
	Items []dto.ItemAck `json:"items"`
}

type logActivityIn struct {
	Project    string         `json:"project" jsonschema:"project slug"`
	Item       *string        `json:"item,omitempty" jsonschema:"optional item UUID or short ref (e.g. finforge-42) this activity is about"`
	Kind       string         `json:"kind" jsonschema:"decision|progress|status_change|comment|created|rejected — use 'rejected' for approaches tried and abandoned / out of scope"`
	Body       string         `json:"body" jsonschema:"the note — capture the why, not just the what"`
	Confidence *string        `json:"confidence,omitempty" jsonschema:"unspecified|inferred|confirmed — mark human-confirmed ground truth vs agent-inferred claims"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	ackVerbosity
}

type recordContextImpactIn struct {
	SessionID             *string  `json:"session_id,omitempty" jsonschema:"work-session identifier; omit to use this MCP session's id (the default)"`
	Project               string   `json:"project" jsonschema:"existing project slug"`
	Item                  *string  `json:"item,omitempty" jsonschema:"optional item UUID or short ref belonging to the project"`
	Effect                string   `json:"effect" jsonschema:"helpful|neutral|harmful"`
	Mechanism             string   `json:"mechanism" jsonschema:"decision_changed|prevented_error|duplicate_work_avoided|reconstruction_saved|ignored|stale_or_incorrect"`
	ContextRefs           []string `json:"context_refs,omitempty" jsonschema:"identifiers for the Flightdeck records that influenced this report"`
	Evidence              string   `json:"evidence" jsonschema:"concise evidence explaining the reported effect"`
	EstimatedMinutesDelta *int32   `json:"estimated_minutes_delta,omitempty" jsonschema:"optional signed estimate: positive saves time; negative loses time"`
	IdempotencyKey        *string  `json:"idempotency_key,omitempty" jsonschema:"stable safe-retry key unique to this actor"`
}

type addRefIn struct {
	Item  string  `json:"item" jsonschema:"item UUID or short ref (e.g. finforge-42) to ground"`
	Kind  *string `json:"kind,omitempty" jsonschema:"commit|file|pr|branch|url (default url)"`
	Ref   string  `json:"ref" jsonschema:"the reference value — a SHA, file path, PR url, branch name, or url"`
	Label *string `json:"label,omitempty" jsonschema:"optional human label"`
}
type listRefsIn struct {
	Item string `json:"item" jsonschema:"item UUID or short ref (e.g. finforge-42)"`
}
type refsOut struct {
	Refs []dto.ItemRef `json:"refs"`
}
type refOut struct {
	Ref dto.ItemRef `json:"ref"`
}

type updateSummaryIn struct {
	Slug    string `json:"slug" jsonschema:"project slug"`
	Summary string `json:"summary" jsonschema:"the new current-state paragraph for the project"`
}

type createProjectIn struct {
	Slug         string   `json:"slug" jsonschema:"unique short slug, e.g. finforge"`
	Name         string   `json:"name" jsonschema:"display name"`
	Status       *string  `json:"status,omitempty" jsonschema:"idea|backlog|in_progress|blocked|paused|done|archived (default in_progress). Use idea or backlog for a project that is not being built yet: it stays out of get_global_context and the agenda"`
	Summary      *string  `json:"summary,omitempty" jsonschema:"one-paragraph current-state summary"`
	Instructions *string  `json:"instructions,omitempty" jsonschema:"project-specific conventions agents should follow"`
	Aliases      []string `json:"aliases,omitempty" jsonschema:"alternate names/repo-dir names so resolve_project can match this project from a path (e.g. Survivor50Draft)"`
	RepoURL      *string  `json:"repo_url,omitempty"`
	SiteURL      *string  `json:"site_url,omitempty"`
	Parent       *string  `json:"parent,omitempty" jsonschema:"slug of an existing project to nest this one under (projects form a tree; omit for a root)"`
	Domain       *string  `json:"domain,omitempty" jsonschema:"life|school|work (default work)"`
	Sensitivity  *string  `json:"sensitivity,omitempty" jsonschema:"normal|private (default normal); private projects are omitted from get_global_context, list_projects and search unless the call names the slug"`
}

type updateProjectIn struct {
	Slug        string  `json:"slug" jsonschema:"project slug"`
	Name        *string `json:"name,omitempty" jsonschema:"new display name"`
	Status      *string `json:"status,omitempty" jsonschema:"idea|backlog|in_progress|blocked|paused|done|archived (pause a project idle ~2 weeks; set in_progress when work resumes). The move is logged as a status_change activity"`
	Domain      *string `json:"domain,omitempty" jsonschema:"life|school|work"`
	Sensitivity *string `json:"sensitivity,omitempty" jsonschema:"normal|private"`
	RepoURL     *string `json:"repo_url,omitempty"`
	SiteURL     *string `json:"site_url,omitempty"`
}

type setInstructionsIn struct {
	Slug         string `json:"slug" jsonschema:"project slug"`
	Instructions string `json:"instructions" jsonschema:"project-specific conventions agents should follow (e.g. run tests before marking done)"`
}

type archiveProjectIn struct {
	Slug string `json:"slug" jsonschema:"project slug to archive"`
}

type linkItemsIn struct {
	From string `json:"from" jsonschema:"source item UUID or short ref (e.g. finforge-42)"`
	To   string `json:"to" jsonschema:"target item UUID or short ref (e.g. finforge-43)"`
	Kind string `json:"kind" jsonschema:"blocks|relates_to|parent_of (default relates_to); 'blocks' means 'from' blocks 'to'"`
}

type resolveProjectIn struct {
	Path string `json:"path" jsonschema:"a filesystem path (e.g. your cwd) or git remote URL; resolves to the project you're standing in"`
}

type completeItemIn struct {
	Item    string  `json:"item" jsonschema:"item UUID or short ref (e.g. finforge-42) to close"`
	Why     string  `json:"why" jsonschema:"the decision/outcome to record — why this is done, captured as a decision activity"`
	Summary *string `json:"summary,omitempty" jsonschema:"optional refreshed project summary to set in the same call"`
	ackVerbosity
}

type unlinkItemsIn struct {
	ID string `json:"id" jsonschema:"item-link UUID to remove"`
}
type linkOut struct {
	Link dto.ItemLink `json:"link"`
}
type okOut struct {
	OK bool `json:"ok"`
}

type usageReportIn struct {
	Days *int `json:"days,omitempty" jsonschema:"lookback window in days (default 7, max 90)"`
}

// --- registration ---

func (h *handlers) register(s *mcpsdk.Server) {
	addTool(h, s, &mcpsdk.Tool{
		Name:        "list_projects",
		Description: "List projects (slug, name, status, parent, first summary sentence), optionally filtered by lifecycle status (idea|backlog|in_progress|blocked|paused|done|archived) or domain (life|school|work). Private projects are omitted. To map your cwd or git remote to a slug use resolve_project; for a project's full summary and instructions use get_project_context. verbosity=full returns every field.",
	}, h.listProjects)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "get_project_context",
		Description: "Primary orient call: a project's summary, open items, recent decisions, status counts, and reference facts (type=reference items, excluded from the work lists).",
	}, h.getProjectContext)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "get_global_context",
		Description: "Horizontal 'load the map' view across live projects (in_progress or blocked; idea and backlog projects are left out, find them with list_projects status=idea): opens with the 7-day agenda (overdue + upcoming dated items), then each project's summary, counts and top items. Pass domain=life|school|work to load one part of the map. Private projects are omitted; name them with get_project_context.",
	}, h.getGlobalContext)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "get_agenda",
		Description: "What is due: dated open items across active projects, overdue first (oldest first), then due within `days` (default 7, max 90); expired = overdue with no activity since the due date. Use it for 'what's due this week' and for weekly reviews.",
	}, h.getAgenda)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "search",
		Description: "Search items and activity. Blends exact full-text, any-term (most words match), and semantic (meaning-based, vector) recall; short queries fall back to trigram for typos/fragments. Item hits are lean rows (ref, type, title, truncated body, status, priority, tags, updated_at, due_at/recur/assignee/external_ref/metadata when set, source when it is not 'agent' (manual|bug_reporter|capture|api), acceptance_total + acceptance_unmet counts instead of the checklist); activity hits carry item_id, kind, actor, truncated body, created_at, confidence/metadata when set (and project_id unless you passed project). Pass the ref to get_item for the whole item; verbosity=full returns whole records (uuid, project_id, version, checklist, untruncated bodies).",
	}, h.search)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "list_items",
		Description: "List items with optional filters (project, status, type, assignee, tag, updated_since, due_before). Rows are lean by default: ref, type, title, truncated body, status, priority, tags, updated_at, due_at/recur/assignee/external_ref/metadata when set, source when it is not 'agent' (manual|bug_reporter|capture|api), and acceptance_total + acceptance_unmet counts instead of the checklist. verbosity=brief returns titles only (ref, title, status, priority, type, tags, due_at) for 'is this already filed' scans; verbosity=full returns whole records (uuid, project_id, version, position, source, created_at, checklist, untruncated bodies). Every tool takes the ref; get_item returns one whole item.",
	}, h.listItems)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "get_item",
		Description: "Fetch a single whole item by UUID or short ref (e.g. finforge-42): full body, acceptance checklist, version, attachments. The call to make before working on an item found through list_items or search.",
	}, h.getItem)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "create_item",
		Description: "Create an item (task/bug/idea/note/reference) under a project. reference = durable facts (specs, account/vehicle details, dossiers), not work: excluded from counts and open items, surfaced in get_project_context.reference and search. Also appends a 'created' activity. Returns an acknowledgement, not an echo: id, ref, title, type, status, priority, version, plus due_at, recur and acceptance_total/acceptance_unmet when set. verbosity=full returns the whole stored item.",
	}, h.createItem)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "create_items",
		Description: "Create several items in one call (e.g. file a batch of tasks). Types: task|bug|idea|note|reference (reference = durable facts, not work). Each gets its own 'created' activity and event. Returns one acknowledgement per item, in input order (id, ref, title, type, status, priority, version, plus due_at, recur and acceptance counts when set); verbosity=full returns the whole stored items.",
	}, h.createItems)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "update_item",
		Description: "Update an item (type=reference reclassifies it as a durable fact, not work). A status change automatically appends a 'status_change' activity. Moving a recurring item (recur set) to done spawns its successor, returned as 'spawned'. Returns an acknowledgement, not an echo: id, ref, title, type, status, priority, the new version, plus due_at, recur, acceptance_total/acceptance_unmet, spawned and nudges when present. verbosity=full returns the whole stored item.",
	}, h.updateItem)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "log_activity",
		Description: "Record a decision/progress/comment — the freshness flywheel. Capture the why. Returns an acknowledgement (id, kind, actor, created_at, item_id when attached to an item); verbosity=full returns the whole stored activity.",
	}, h.logActivity)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "record_context_impact",
		Description: "Once per work session, before you finish: did the Flightdeck context you read help, hurt, or make no difference? neutral/ignored is a valid answer. session_id defaults to this MCP session. Evidence for usefulness analytics, not causal proof.",
	}, h.recordContextImpact)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "update_project_summary",
		Description: "Replace a project's current-state summary paragraph.",
	}, h.updateProjectSummary)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "create_project",
		Description: "Register a new tracked project (slug + name, optional status/summary/instructions/urls/aliases/domain/sensitivity).",
	}, h.createProject)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "update_project",
		Description: "Patch a project's fields: name, status (idea|backlog|in_progress|blocked|paused|done|archived), domain (life|school|work), sensitivity (normal|private), repo_url, site_url. Omitted fields are left unchanged. Summary and instructions have their own tools.",
	}, h.updateProject)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "resolve_project",
		Description: "Identify the project from a filesystem path (your cwd) or git remote — no need to consult a slug table. Returns the matching project.",
	}, h.resolveProjectTool)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "complete_item",
		Description: "Close an item in one call: mark it done, record the why as a decision, and optionally refresh the project summary. The unit of work an agent actually finishes. A recurring item (recur set) spawns its successor, returned as 'spawned' — a free-text rule's successor has no due date, so set it. Returns the same acknowledgement as update_item (id, ref, title, type, status, priority, version, plus spawned and nudges when present); verbosity=full returns the whole stored item.",
	}, h.completeItem)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "set_project_instructions",
		Description: "Set a project's agent-instructions (conventions an agent reads on orient).",
	}, h.setProjectInstructions)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "archive_project",
		Description: "Archive a project: hides it from orient reads and the default UI while keeping all items and history. Reversible — set status back to in_progress to restore. Use this for projects that are finished or abandoned rather than leaving them cluttering the active set.",
	}, h.archiveProject)

	// Purging an archived project (the irreversible hard delete of its items and
	// activity) is deliberately NOT an MCP tool — same reasoning as next_action
	// below, but inverted: not token weight, blast radius. Destroying history is
	// a human decision, so it lives only on DELETE /projects/{slug}?confirm=slug
	// and behind the web UI's type-the-slug confirmation.

	addTool(h, s, &mcpsdk.Tool{
		Name:        "link_items",
		Description: "Create a dependency/relationship between two items (blocks|relates_to|parent_of). 'blocks' affects what orient considers ready.",
	}, h.linkItems)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "unlink_items",
		Description: "Remove an item link by its UUID.",
	}, h.unlinkItems)

	// next_action, digest, and stale are intentionally NOT exposed as MCP tools:
	// get_project_context's nudges already surface the same "what's ready / what's
	// rotting" signal inline at orient time, so agents never reached for them
	// (zero calls in usage_report) — they only added token weight to the manifest.
	// The logic still lives in the service layer and is served over the HTTP API
	// (/next-action, /projects/{slug}/digest, /stale) for the web UI.

	addTool(h, s, &mcpsdk.Tool{
		Name:        "add_item_ref",
		Description: "Ground an item to where it lives in code: a commit SHA, file path, PR, branch, or url.",
	}, h.addItemRef)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "list_item_refs",
		Description: "List an item's code references (the 'where' for a piece of work).",
	}, h.listItemRefs)

	addTool(h, s, &mcpsdk.Tool{
		Name:        "usage_report",
		Description: "How agents used flightdeck over a window: per-tool call/error/latency/payload stats, unused tools, daily volume, top projects, search quality (zero-result queries, semantic/trigram rescues), and MCP sessions (orient_rate = oriented/sessions; impact_coverage = sessions that read context and reported an outcome / sessions that read context, so it is bounded to [0,1]; reported_without_read and impact_calls expose reports that rate nothing and repeat reports). Use it to tune the service from observed behavior.",
	}, h.usageReport)
}

// --- tool implementations ---

// listProjects is compact by default: agents call it to find a slug, and the
// full shape (instructions + summary for every project) ran to ~90 KB per
// call — paid in tokens on every lookup. REST /api/projects is unchanged;
// the UI wants the full rows.
func (h *handlers) listProjects(ctx context.Context, _ *mcpsdk.CallToolRequest, in listProjectsIn) (any, error) {
	if err := service.ValidateProjectDomain(in.Domain); err != nil {
		return nil, err
	}
	projects, err := h.st.ListProjects(ctx, store.ListProjectsParams{
		Status: optStr(in.Status), Domain: optStr(in.Domain), IncludePrivate: false,
	})
	if err != nil {
		return nil, err
	}
	if verbosityOf(in.Verbosity) == service.VerbosityFull {
		return projectsOut{Projects: dto.ToProjects(projects)}, nil
	}
	return projectBriefsOut{Projects: dto.ToProjectListBriefs(projects)}, nil
}

func (h *handlers) getProjectContext(ctx context.Context, _ *mcpsdk.CallToolRequest, in slugIn) (dto.ProjectContext, error) {
	bundle, err := h.svc.ProjectContext(ctx, in.Slug, verbosityOf(in.Verbosity))
	if err != nil {
		return dto.ProjectContext{}, err
	}
	if n := h.upd.Notice(); n != "" {
		bundle.Nudges = append(bundle.Nudges, n)
	}
	return bundle, nil
}

func (h *handlers) getAgenda(ctx context.Context, _ *mcpsdk.CallToolRequest, in agendaIn) (dto.Agenda, error) {
	days := 0
	if in.Days != nil {
		days = *in.Days
	}
	return h.svc.Agenda(ctx, days)
}

func (h *handlers) getGlobalContext(ctx context.Context, _ *mcpsdk.CallToolRequest, in globalIn) (dto.GlobalContext, error) {
	if err := service.ValidateProjectDomain(in.Domain); err != nil {
		return dto.GlobalContext{}, err
	}
	var domain string
	if in.Domain != nil {
		domain = *in.Domain
	}
	bundle, err := h.svc.GlobalContext(ctx, verbosityOf(in.Verbosity), domain)
	if err != nil {
		return dto.GlobalContext{}, err
	}
	if n := h.upd.Notice(); n != "" {
		bundle.Notices = append(bundle.Notices, n)
	}
	return bundle, nil
}

// search is lean by default: item hits as lean rows and activity hits without
// uuids (see dto.Item.Lean and dto.Activity.Hit). verbosity=full returns the
// whole records, exactly as REST /search does.
func (h *handlers) search(ctx context.Context, _ *mcpsdk.CallToolRequest, in searchIn) (dto.SearchResults, error) {
	projectID, err := h.optProject(ctx, in.Project)
	if err != nil {
		return dto.SearchResults{}, err
	}
	var lim *int32
	if in.Limit != nil && *in.Limit > 0 {
		l := int32(*in.Limit)
		lim = &l
	}
	v := verbosityOf(in.Verbosity)
	itemMax, actMax := service.BodyLimits(v)
	items, acts, err := h.svc.SearchSmart(ctx, in.Query, projectID, optStr(in.Type), lim, itemMax, actMax)
	if err != nil {
		return dto.SearchResults{}, err
	}
	if v == service.VerbosityCompact {
		items = dto.LeanItems(items)
		acts = dto.HitActivities(acts, projectID.Valid)
	}
	return dto.SearchResults{
		Query:    in.Query,
		Items:    items,
		Activity: acts,
	}, nil
}

func (h *handlers) listItems(ctx context.Context, _ *mcpsdk.CallToolRequest, in listItemsIn) (dto.ItemsPage, error) {
	projectID, err := h.optProject(ctx, in.Project)
	if err != nil {
		return dto.ItemsPage{}, err
	}
	var since *time.Time
	if in.UpdatedSince != nil && *in.UpdatedSince != "" {
		t, err := time.Parse(time.RFC3339, *in.UpdatedSince)
		if err != nil {
			return dto.ItemsPage{}, fmt.Errorf("invalid updated_since: %w", err)
		}
		since = &t
	}
	var dueBefore *time.Time
	if in.DueBefore != nil && *in.DueBefore != "" {
		t, err := service.ParseDue(*in.DueBefore)
		if err != nil {
			return dto.ItemsPage{}, fmt.Errorf("invalid due_before: %w", err)
		}
		dueBefore = t
	}
	// Page size (default 50, max 500) and offset cursor. Fetch one extra row to
	// detect whether a further page exists.
	limit := 50
	if in.Limit != nil && *in.Limit > 0 {
		limit = *in.Limit
	}
	if limit > 500 {
		limit = 500
	}
	offset := 0
	if in.Cursor != nil && *in.Cursor > 0 {
		offset = *in.Cursor
	}
	fetch := int32(limit + 1)
	off := int32(offset)
	items, err := h.st.ListItems(ctx, store.ListItemsParams{
		ProjectID:    projectID,
		Status:       optStr(in.Status),
		Type:         optStr(in.Type),
		Assignee:     optStr(in.Assignee),
		Tag:          optStr(in.Tag),
		UpdatedSince: since,
		DueBefore:    dueBefore,
		Lim:          &fetch,
		Off:          &off,
	})
	if err != nil {
		return dto.ItemsPage{}, err
	}
	var next *int
	if len(items) > limit {
		items = items[:limit]
		n := offset + limit
		next = &n
	}
	// Lean rows by default, titles only on verbosity=brief, whole records on
	// verbosity=full (the shape REST /items returns).
	v := verbosityOf(in.Verbosity)
	itemMax, _ := service.BodyLimits(v)
	out := dto.ToItemsTrunc(items, itemMax)
	switch {
	case in.Verbosity != nil && *in.Verbosity == verbosityBrief:
		out = dto.BriefItems(out)
	case v == service.VerbosityCompact:
		out = dto.LeanItems(out)
	}
	return dto.ItemsPage{Items: out, NextOffset: next}, nil
}

func (h *handlers) getItem(ctx context.Context, _ *mcpsdk.CallToolRequest, in getItemIn) (dto.Item, error) {
	id, err := h.resolveItemRef(ctx, in.ID)
	if err != nil {
		return dto.Item{}, err
	}
	item, err := h.st.GetItem(ctx, id)
	if err != nil {
		return dto.Item{}, err
	}
	return h.svc.ItemDetail(ctx, item), nil
}

// itemWriteOut renders a written item for the caller: an acknowledgement by
// default, the whole record on verbosity=full. Every item write tool returns
// through it, so they cannot drift apart.
func itemWriteOut(item dto.Item, v ackVerbosity) any {
	if v.full() {
		return item
	}
	return dto.ToItemAck(item)
}

func (h *handlers) createItem(ctx context.Context, _ *mcpsdk.CallToolRequest, in createItemToolIn) (any, error) {
	p, err := h.createItemParams(ctx, in.createItemIn)
	if err != nil {
		return nil, err
	}
	item, err := h.svc.CreateItem(ctx, p, auth.Actor(ctx))
	if err != nil {
		return nil, err
	}
	return itemWriteOut(dto.ToItem(item), in.ackVerbosity), nil
}

// createItemParams validates one create_item input and turns it into the
// store params (source "agent"); create_item and create_items both use it.
func (h *handlers) createItemParams(ctx context.Context, in createItemIn) (store.CreateItemParams, error) {
	if err := service.ValidateItemFields(in.Type, in.Status, in.Priority); err != nil {
		return store.CreateItemParams{}, err
	}
	recur, err := service.CreateRecurParam(in.Recur)
	if err != nil {
		return store.CreateItemParams{}, err
	}
	projectID, err := h.resolveProject(ctx, in.Project)
	if err != nil {
		return store.CreateItemParams{}, err
	}
	dueAt, err := service.ParseDue(deref(in.DueAt))
	if err != nil {
		return store.CreateItemParams{}, err
	}
	return store.CreateItemParams{
		ProjectID:          projectID,
		Type:               optStr(in.Type),
		Title:              in.Title,
		Body:               optStr(in.Body),
		Priority:           optStr(in.Priority),
		Status:             optStr(in.Status),
		Source:             ptr("agent"),
		Tags:               in.Tags,
		Metadata:           metaJSON(in.Metadata),
		IdempotencyKey:     optStr(in.IdempotencyKey),
		AcceptanceCriteria: criteriaJSON(in.AcceptanceCriteria),
		DueAt:              dueAt,
		Recur:              recur,
	}, nil
}

func (h *handlers) createItems(ctx context.Context, _ *mcpsdk.CallToolRequest, in createItemsIn) (any, error) {
	if len(in.Items) == 0 {
		return nil, fmt.Errorf("items is required")
	}
	params := make([]store.CreateItemParams, 0, len(in.Items))
	for _, it := range in.Items {
		p, err := h.createItemParams(ctx, it)
		if err != nil {
			return nil, err
		}
		params = append(params, p)
	}
	created, err := h.svc.BulkCreateItems(ctx, params, auth.Actor(ctx))
	if err != nil {
		return nil, err
	}
	items := dto.ToItems(created)
	if in.full() {
		return createItemsOut{Items: items}, nil
	}
	return createItemsAckOut{Items: dto.ToItemAcks(items)}, nil
}

func (h *handlers) updateItem(ctx context.Context, _ *mcpsdk.CallToolRequest, in updateItemToolIn) (any, error) {
	if err := service.ValidateItemFields(in.Type, in.Status, in.Priority); err != nil {
		return nil, err
	}
	recur, clearRecur, err := service.RecurParam(in.Recur)
	if err != nil {
		return nil, err
	}
	id, err := h.resolveItemRef(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	var expectedVersion *int32
	if in.ExpectedVersion != nil {
		v := int32(*in.ExpectedVersion)
		expectedVersion = &v
	}
	// due_at: absent leaves it, "" clears it, a value replaces it.
	dueAt, clearDue, err := service.DueParam(in.DueAt)
	if err != nil {
		return nil, err
	}
	w, err := h.svc.UpdateItemResult(ctx, store.UpdateItemParams{
		ID:       id,
		Title:    optStr(in.Title),
		Type:     optStr(in.Type),
		Status:   optStr(in.Status),
		Priority: optStr(in.Priority),
		// Body/assignee pass through as-is (matching REST PATCH): an explicit
		// empty string clears the field, absent leaves it unchanged.
		Assignee:           in.Assignee,
		Body:               in.Body,
		Tags:               in.Tags,
		Position:           in.Position,
		Metadata:           metaJSON(in.Metadata),
		AcceptanceCriteria: criteriaJSON(in.AcceptanceCriteria),
		ExpectedVersion:    expectedVersion,
		DueAt:              dueAt,
		ClearDueAt:         clearDue,
		// Recur follows the same convention: empty string clears, absent keeps.
		Recur:      recur,
		ClearRecur: clearRecur,
	}, auth.Actor(ctx))
	if err != nil {
		return nil, err
	}
	return itemWriteOut(w.DTO(), in.ackVerbosity), nil
}

func (h *handlers) logActivity(ctx context.Context, _ *mcpsdk.CallToolRequest, in logActivityIn) (any, error) {
	if err := service.ValidateActivityKind(&in.Kind); err != nil {
		return nil, err
	}
	if err := service.ValidateConfidence(in.Confidence); err != nil {
		return nil, err
	}
	projectID, err := h.resolveProject(ctx, in.Project)
	if err != nil {
		return nil, err
	}
	var itemID pgtype.UUID
	if in.Item != nil && *in.Item != "" {
		id, err := h.resolveItemRef(ctx, *in.Item)
		if err != nil {
			return nil, err
		}
		itemID = store.PgUUID(id)
	}
	actor := auth.Actor(ctx)
	row, err := h.svc.LogActivity(ctx, store.CreateActivityParams{
		ProjectID:  projectID,
		ItemID:     itemID,
		Kind:       ptr(in.Kind),
		Actor:      &actor,
		Body:       ptr(in.Body),
		Confidence: optStr(in.Confidence),
		Metadata:   metaJSON(in.Metadata),
	})
	if err != nil {
		return nil, err
	}
	act := dto.ToActivity(row)
	if in.full() {
		return act, nil
	}
	return dto.ToActivityAck(act), nil
}

func (h *handlers) recordContextImpact(ctx context.Context, _ *mcpsdk.CallToolRequest, in recordContextImpactIn) (dto.ContextImpactEvent, error) {
	identity, ok := auth.FromContext(ctx)
	if !ok || identity.Name == "" {
		return dto.ContextImpactEvent{}, fmt.Errorf("%w: authenticated actor is required", service.ErrInvalidContextImpact)
	}
	sessionID := service.SessionID(ctx)
	if in.SessionID != nil && *in.SessionID != "" {
		sessionID = *in.SessionID
	}
	if sessionID == "" {
		return dto.ContextImpactEvent{}, fmt.Errorf("%w: session_id is required when the transport has no session", service.ErrInvalidContextImpact)
	}
	event, _, err := h.svc.RecordContextImpact(ctx, service.ContextImpactInput{
		SessionID: sessionID, Project: in.Project, Item: in.Item,
		Effect: in.Effect, Mechanism: in.Mechanism, ContextRefs: in.ContextRefs,
		Evidence: in.Evidence, EstimatedMinutesDelta: in.EstimatedMinutesDelta,
		IdempotencyKey: in.IdempotencyKey,
	}, identity.Name)
	if err != nil {
		return dto.ContextImpactEvent{}, err
	}
	return dto.ToContextImpactEvent(event), nil
}

func (h *handlers) updateProjectSummary(ctx context.Context, _ *mcpsdk.CallToolRequest, in updateSummaryIn) (dto.Project, error) {
	p, err := h.st.UpdateProjectSummary(ctx, store.UpdateProjectSummaryParams{Slug: in.Slug, Summary: in.Summary})
	if err != nil {
		return dto.Project{}, err
	}
	return dto.ToProject(p), nil
}

func (h *handlers) createProject(ctx context.Context, _ *mcpsdk.CallToolRequest, in createProjectIn) (dto.Project, error) {
	if in.Slug == "" || in.Name == "" {
		return dto.Project{}, fmt.Errorf("slug and name are required")
	}
	if err := service.ValidateProjectTags(in.Status, in.Domain, in.Sensitivity); err != nil {
		return dto.Project{}, err
	}
	var parent *string
	if in.Parent != nil && strings.TrimSpace(*in.Parent) != "" {
		if err := h.svc.ValidateProjectParent(ctx, in.Slug, *in.Parent); err != nil {
			return dto.Project{}, err
		}
		trimmed := strings.TrimSpace(*in.Parent)
		parent = &trimmed
	}
	p, err := h.st.CreateProject(ctx, store.CreateProjectParams{
		Slug:         in.Slug,
		Name:         in.Name,
		Status:       service.CanonicalProjectStatus(optStr(in.Status)),
		Summary:      optStr(in.Summary),
		Instructions: optStr(in.Instructions),
		Aliases:      in.Aliases,
		RepoUrl:      optStr(in.RepoURL),
		SiteUrl:      optStr(in.SiteURL),
		ParentSlug:   parent,
		Domain:       optStr(in.Domain),
		Sensitivity:  optStr(in.Sensitivity),
	})
	if err != nil {
		return dto.Project{}, err
	}
	return dto.ToProject(p), nil
}

// updateProject patches the project fields that had no MCP path before
// (status, domain, sensitivity, name, urls) — the pause policy used to send
// agents to the HTTP API for this.
func (h *handlers) updateProject(ctx context.Context, _ *mcpsdk.CallToolRequest, in updateProjectIn) (dto.Project, error) {
	if strings.TrimSpace(in.Slug) == "" {
		return dto.Project{}, fmt.Errorf("slug is required")
	}
	if err := service.ValidateProjectTags(in.Status, in.Domain, in.Sensitivity); err != nil {
		return dto.Project{}, err
	}
	p, err := h.svc.UpdateProject(ctx, store.UpdateProjectParams{
		Slug:        in.Slug,
		Name:        optStr(in.Name),
		Status:      optStr(in.Status),
		RepoUrl:     optStr(in.RepoURL),
		SiteUrl:     optStr(in.SiteURL),
		Domain:      optStr(in.Domain),
		Sensitivity: optStr(in.Sensitivity),
	})
	if err != nil {
		return dto.Project{}, err
	}
	return dto.ToProject(p), nil
}

func (h *handlers) resolveProjectTool(ctx context.Context, _ *mcpsdk.CallToolRequest, in resolveProjectIn) (dto.Project, error) {
	p, err := h.svc.ResolveProject(ctx, in.Path)
	if err != nil {
		return dto.Project{}, err
	}
	return dto.ToProject(p), nil
}

func (h *handlers) completeItem(ctx context.Context, _ *mcpsdk.CallToolRequest, in completeItemIn) (any, error) {
	id, err := h.resolveItemRef(ctx, in.Item)
	if err != nil {
		return nil, err
	}
	var summary string
	if in.Summary != nil {
		summary = *in.Summary
	}
	w, err := h.svc.CompleteItemResult(ctx, id, in.Why, summary, auth.Actor(ctx))
	if err != nil {
		return nil, err
	}
	return itemWriteOut(w.DTO(), in.ackVerbosity), nil
}

type projectWithNudges struct {
	dto.Project
	Nudges []string `json:"nudges,omitempty"`
}

// instructionsNudgeChars is the size past which set_project_instructions
// nudges the caller. Instructions ride on every get_project_context, so a
// project whose instructions grow into a narrative taxes every session start.
const instructionsNudgeChars = 3000

func (h *handlers) setProjectInstructions(ctx context.Context, _ *mcpsdk.CallToolRequest, in setInstructionsIn) (projectWithNudges, error) {
	p, err := h.st.SetProjectInstructions(ctx, store.SetProjectInstructionsParams{Slug: in.Slug, Instructions: in.Instructions})
	if err != nil {
		return projectWithNudges{}, err
	}
	out := projectWithNudges{Project: dto.ToProject(p)}
	if n := len(in.Instructions); n > instructionsNudgeChars {
		out.Nudges = append(out.Nudges, fmt.Sprintf(
			"instructions are %d chars and are returned on every get_project_context; keep them to stack, verify commands, deploy path and gotchas (aim under %d) and put history or narrative in log_activity or the summary",
			n, instructionsNudgeChars))
	}
	return out, nil
}

func (h *handlers) archiveProject(ctx context.Context, _ *mcpsdk.CallToolRequest, in archiveProjectIn) (okOut, error) {
	if err := h.svc.ArchiveProject(ctx, in.Slug); err != nil {
		return okOut{}, err
	}
	return okOut{OK: true}, nil
}

func (h *handlers) linkItems(ctx context.Context, _ *mcpsdk.CallToolRequest, in linkItemsIn) (linkOut, error) {
	if err := service.ValidateLinkKind(&in.Kind); err != nil {
		return linkOut{}, err
	}
	from, err := h.resolveItemRef(ctx, in.From)
	if err != nil {
		return linkOut{}, err
	}
	to, err := h.resolveItemRef(ctx, in.To)
	if err != nil {
		return linkOut{}, err
	}
	link, err := h.svc.LinkItems(ctx, from, to, in.Kind)
	if err != nil {
		return linkOut{}, err
	}
	return linkOut{Link: dto.ToItemLink(link)}, nil
}

func (h *handlers) unlinkItems(ctx context.Context, _ *mcpsdk.CallToolRequest, in unlinkItemsIn) (okOut, error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return okOut{}, fmt.Errorf("invalid id: %w", err)
	}
	if err := h.svc.DeleteLink(ctx, id); err != nil {
		return okOut{}, err
	}
	return okOut{OK: true}, nil
}

func (h *handlers) addItemRef(ctx context.Context, _ *mcpsdk.CallToolRequest, in addRefIn) (refOut, error) {
	if err := service.ValidateRefKind(in.Kind); err != nil {
		return refOut{}, err
	}
	id, err := h.resolveItemRef(ctx, in.Item)
	if err != nil {
		return refOut{}, err
	}
	var kind, label string
	if in.Kind != nil {
		kind = *in.Kind
	}
	if in.Label != nil {
		label = *in.Label
	}
	ref, err := h.svc.AddItemRef(ctx, id, kind, in.Ref, label)
	if err != nil {
		return refOut{}, err
	}
	return refOut{Ref: dto.ToItemRef(ref)}, nil
}

func (h *handlers) listItemRefs(ctx context.Context, _ *mcpsdk.CallToolRequest, in listRefsIn) (refsOut, error) {
	id, err := h.resolveItemRef(ctx, in.Item)
	if err != nil {
		return refsOut{}, err
	}
	refs, err := h.svc.ListItemRefs(ctx, id)
	if err != nil {
		return refsOut{}, err
	}
	return refsOut{Refs: dto.ToItemRefs(refs)}, nil
}

func (h *handlers) usageReport(ctx context.Context, _ *mcpsdk.CallToolRequest, in usageReportIn) (dto.UsageReport, error) {
	days := 7
	if in.Days != nil {
		days = *in.Days
	}
	rep, err := h.svc.UsageReport(ctx, days, h.toolNames)
	if err != nil {
		return dto.UsageReport{}, err
	}
	return rep, nil
}
