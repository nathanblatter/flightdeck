// Package dto holds the clean, agent-friendly JSON shapes shared by the HTTP
// API and the MCP server. They drop the generated tsvector `search` column and
// other internals, keeping payloads compact — the whole point of the project is
// orienting an agent for as few tokens as possible.
//
// UUIDs are rendered as strings and metadata as objects so the MCP SDK's
// generated output schemas match the marshaled values (uuid.UUID infers as a
// byte array, json.RawMessage as a string — both would fail schema validation).
package dto

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"flightdeck/internal/store"
)

func toMeta(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return nil
	}
	return m
}

type Project struct {
	ID     string `json:"id"`
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Parent is the slug of the parent project when this project is part of a
	// tree (e.g. a work area with sub-projects). Absent for roots.
	Parent *string `json:"parent,omitempty"`
	// Domain is the part of life the project belongs to (life|school|work);
	// Sensitivity is normal|private. A private project is left out of every
	// cross-project surface unless the call names its slug.
	Domain       string    `json:"domain"`
	Sensitivity  string    `json:"sensitivity"`
	Summary      string    `json:"summary"`
	Instructions string    `json:"instructions,omitempty"`
	Aliases      []string  `json:"aliases,omitempty"`
	RepoURL      *string   `json:"repo_url,omitempty"`
	SiteURL      *string   `json:"site_url,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	// ItemCounts is items per status (reference items excluded). Only the
	// REST project listing fills it, for the projects board cards.
	ItemCounts map[string]int `json:"item_counts,omitempty"`
}

func ToProject(p store.Project) Project {
	var aliases []string
	if len(p.Aliases) > 0 {
		aliases = p.Aliases
	}
	return Project{
		ID: p.ID.String(), Slug: p.Slug, Name: p.Name, Status: p.Status, Parent: p.ParentSlug,
		Domain: p.Domain, Sensitivity: p.Sensitivity,
		Summary: p.Summary, Instructions: p.Instructions, Aliases: aliases,
		RepoURL: p.RepoUrl, SiteURL: p.SiteUrl,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

// mapSlice converts a slice element by element. The result is never nil, so
// an empty list encodes as [] rather than null.
func mapSlice[T, U any](in []T, f func(T) U) []U {
	out := make([]U, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

func ToProjects(ps []store.Project) []Project {
	return mapSlice(ps, ToProject)
}

type Item struct {
	ID string `json:"id"`
	// Ref is the short, stable handle (e.g. "finforge-42") accepted anywhere an
	// id is — cheaper for an agent to carry across calls than the UUID.
	Ref         string         `json:"ref"`
	ProjectID   string         `json:"project_id"`
	Type        string         `json:"type"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Status      string         `json:"status"`
	Priority    string         `json:"priority"`
	Assignee    *string        `json:"assignee,omitempty"`
	Position    float64        `json:"position"`
	Source      string         `json:"source"`
	ExternalRef *string        `json:"external_ref,omitempty"`
	Tags        []string       `json:"tags"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	ClosedAt    *time.Time     `json:"closed_at,omitempty"`
	// DueAt is the optional date the item must be done by. Dated items feed the
	// cross-project agenda and the overdue nudges on orient.
	DueAt *time.Time `json:"due_at,omitempty"`
	// Recur is the recurrence rule: an interval (P1Y, P6M, P10D) applied to
	// due_at when the item is completed, or free text an agent interprets.
	// Completing an item with a rule spawns its successor.
	Recur *string `json:"recur,omitempty"`
	// Version is the optimistic-concurrency counter — pass it back as
	// expected_version on update to detect a concurrent edit (conflict).
	Version int `json:"version"`
	// Blocked annotations are populated only by orient / next_action views.
	Blocked   bool     `json:"blocked,omitempty"`
	BlockedBy []string `json:"blocked_by,omitempty"`
	// AcceptanceCriteria is the definition-of-done checklist; AcceptanceUnmet is
	// the count of criteria not yet satisfied (the contract still owed).
	AcceptanceCriteria []Criterion `json:"acceptance_criteria,omitempty"`
	AcceptanceUnmet    int         `json:"acceptance_unmet,omitempty"`
	// shape switches MarshalJSON away from the full record (see itemShape).
	// Set by Item.Compact(), Item.Lean() or Item.Brief(); never serialized
	// itself. The zero value is the full shape, which REST always returns.
	shape itemShape
	// Attachments (screenshots) are populated on single-item fetches only —
	// list views skip them to avoid an N+1.
	Attachments []Attachment `json:"attachments,omitempty"`
	// Spawned is the recurrence successor created when this item was
	// completed; populated only on the update_item / complete_item response
	// that closed it. Nudges ride alongside (e.g. a free-text rule's successor
	// has no due date yet).
	Spawned *ItemBrief `json:"spawned,omitempty"`
	Nudges  []string   `json:"nudges,omitempty"`
}

// Criterion is one definition-of-done checklist entry on an item.
type Criterion struct {
	Text string `json:"text"`
	Done bool   `json:"done"`
}

func toCriteria(raw json.RawMessage) ([]Criterion, int) {
	if len(raw) == 0 {
		return nil, 0
	}
	var cs []Criterion
	if err := json.Unmarshal(raw, &cs); err != nil || len(cs) == 0 {
		return nil, 0
	}
	unmet := 0
	for _, c := range cs {
		if !c.Done {
			unmet++
		}
	}
	return cs, unmet
}

func ToItem(i store.Item) Item { return ToItemTrunc(i, 0) }

// ToItemTrunc converts an item, truncating the body to maxBody runes (0 = full).
// Truncated bodies carry a trailing ellipsis so an agent knows to fetch the full
// item via get_item; everything else is preserved.
func ToItemTrunc(i store.Item, maxBody int) Item {
	tags := i.Tags
	if tags == nil {
		tags = []string{}
	}
	criteria, unmet := toCriteria(i.AcceptanceCriteria)
	return Item{
		ID: i.ID.String(), Ref: i.Ref, ProjectID: i.ProjectID.String(), Type: i.Type, Title: i.Title, Body: trunc(i.Body, maxBody),
		Status: i.Status, Priority: i.Priority, Assignee: i.Assignee, Position: i.Position,
		Source: i.Source, ExternalRef: i.ExternalRef, Tags: tags, Metadata: toMeta(i.Metadata),
		CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt, ClosedAt: i.ClosedAt, DueAt: i.DueAt, Recur: i.Recur, Version: int(i.Version),
		AcceptanceCriteria: criteria, AcceptanceUnmet: unmet,
	}
}

func ToItems(items []store.Item) []Item { return ToItemsTrunc(items, 0) }

func ToItemsTrunc(items []store.Item, maxBody int) []Item {
	return mapSlice(items, func(it store.Item) Item { return ToItemTrunc(it, maxBody) })
}

// sourceAgent is the items.source of anything an agent filed over MCP: nine
// items in ten, so the lean row leaves it implicit.
const sourceAgent = "agent"

// itemShape selects how an Item is serialized for an agent.
type itemShape uint8

const (
	// shapeFull is the whole record, as REST and verbosity=full return it.
	shapeFull itemShape = iota
	// shapeCompact is the orient shape (get_project_context open items): no
	// uuid, project_id, position, source, created_at, closed_at or version —
	// fields an agent working from a project bundle never passes back (ref is
	// the handle everywhere).
	shapeCompact
	// shapeLean is the list/search row: the orient shape with the acceptance
	// checklist collapsed to its counts (acceptance_total, acceptance_unmet).
	// The checklist text is what get_item is for; a row in a list of fifty
	// only needs to say how much of the contract is still owed. It also says
	// where an item came from when that is not an agent (source: manual,
	// bug_reporter, capture, api), because intake triage works from lists.
	shapeLean
	// shapeBrief is the titles-only row for "what is already filed" scans:
	// ref, title, status, priority, type, plus tags and due_at when set.
	shapeBrief
)

// Compact marks the item for the orient shape (see shapeCompact).
func (i Item) Compact() Item {
	i.shape = shapeCompact
	return i
}

// Lean marks the item for the list/search row shape (see shapeLean).
func (i Item) Lean() Item {
	i.shape = shapeLean
	return i
}

// Brief marks the item for the titles-only shape (see shapeBrief).
func (i Item) Brief() Item {
	i.shape = shapeBrief
	return i
}

// LeanItems marks every item for the list/search row shape.
func LeanItems(items []Item) []Item {
	return mapSlice(items, Item.Lean)
}

// BriefItems marks every item for the titles-only shape.
func BriefItems(items []Item) []Item {
	return mapSlice(items, Item.Brief)
}

// briefItem is the titles-only JSON shape of an Item (shapeBrief).
type briefItem struct {
	Ref      string     `json:"ref"`
	Title    string     `json:"title"`
	Status   string     `json:"status"`
	Priority string     `json:"priority"`
	Type     string     `json:"type"`
	Tags     []string   `json:"tags,omitempty"`
	DueAt    *time.Time `json:"due_at,omitempty"`
}

// compactItem is the lean JSON shape of an Item on compact orient bundles,
// and (with the checklist collapsed to AcceptanceTotal) of a list/search row.
type compactItem struct {
	Ref         string  `json:"ref"`
	Type        string  `json:"type"`
	Title       string  `json:"title"`
	Body        string  `json:"body,omitempty"`
	Status      string  `json:"status"`
	Priority    string  `json:"priority"`
	Assignee    *string `json:"assignee,omitempty"`
	ExternalRef *string `json:"external_ref,omitempty"`
	// Source is only set on the lean row, and only when it is not "agent".
	Source             string         `json:"source,omitempty"`
	Tags               []string       `json:"tags,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
	UpdatedAt          time.Time      `json:"updated_at"`
	DueAt              *time.Time     `json:"due_at,omitempty"`
	Recur              *string        `json:"recur,omitempty"`
	Blocked            bool           `json:"blocked,omitempty"`
	BlockedBy          []string       `json:"blocked_by,omitempty"`
	AcceptanceCriteria []Criterion    `json:"acceptance_criteria,omitempty"`
	// AcceptanceTotal is only set on the lean row, where it stands in for the
	// checklist text: total criteria, of which AcceptanceUnmet are not done.
	AcceptanceTotal int `json:"acceptance_total,omitempty"`
	AcceptanceUnmet int `json:"acceptance_unmet,omitempty"`
}

// MarshalJSON emits the full shape unless the item was marked Compact(),
// Lean() or Brief().
func (i Item) MarshalJSON() ([]byte, error) {
	switch i.shape {
	case shapeFull:
		type plain Item // no methods: avoids recursing into MarshalJSON
		return json.Marshal(plain(i))
	case shapeBrief:
		return json.Marshal(briefItem{
			Ref: i.Ref, Title: i.Title, Status: i.Status, Priority: i.Priority, Type: i.Type,
			Tags: i.Tags, DueAt: i.DueAt,
		})
	case shapeCompact, shapeLean:
		out := compactItem{
			Ref: i.Ref, Type: i.Type, Title: i.Title, Body: i.Body, Status: i.Status, Priority: i.Priority,
			Assignee: i.Assignee, ExternalRef: i.ExternalRef, Tags: i.Tags, Metadata: i.Metadata,
			UpdatedAt: i.UpdatedAt, DueAt: i.DueAt, Recur: i.Recur, Blocked: i.Blocked, BlockedBy: i.BlockedBy,
			AcceptanceCriteria: i.AcceptanceCriteria, AcceptanceUnmet: i.AcceptanceUnmet,
		}
		if i.shape == shapeLean {
			out.AcceptanceTotal = len(i.AcceptanceCriteria)
			out.AcceptanceCriteria = nil
			if i.Source != sourceAgent {
				out.Source = i.Source
			}
		}
		return json.Marshal(out)
	}
	return nil, fmt.Errorf("dto: unknown item shape %d", i.shape)
}

// ItemAck is what a write tool returns by default: proof the write landed and
// everything the server decided, without echoing back the text the caller
// just sent (body, checklist, metadata). id and ref are the handles, title
// confirms which item was hit, version is the optimistic-lock counter for the
// next update. verbosity=full returns the whole Item instead.
type ItemAck struct {
	ID       string `json:"id"`
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
	Version  int    `json:"version"`
	// DueAt and Recur are echoed when set: the server computes the stored
	// instant from a bare date and canonicalizes an interval rule.
	DueAt *time.Time `json:"due_at,omitempty"`
	Recur *string    `json:"recur,omitempty"`
	// AcceptanceTotal / AcceptanceUnmet count the definition-of-done checklist
	// (absent when the item has none).
	AcceptanceTotal int `json:"acceptance_total,omitempty"`
	AcceptanceUnmet int `json:"acceptance_unmet,omitempty"`
	// Spawned and Nudges are exactly what the full shape carries.
	Spawned *ItemBrief `json:"spawned,omitempty"`
	Nudges  []string   `json:"nudges,omitempty"`
}

// ToItemAck reduces a written item to its acknowledgement.
func ToItemAck(i Item) ItemAck {
	return ItemAck{
		ID: i.ID, Ref: i.Ref, Title: i.Title, Type: i.Type, Status: i.Status, Priority: i.Priority,
		Version: i.Version, DueAt: i.DueAt, Recur: i.Recur,
		AcceptanceTotal: len(i.AcceptanceCriteria), AcceptanceUnmet: i.AcceptanceUnmet,
		Spawned: i.Spawned, Nudges: i.Nudges,
	}
}

// ToItemAcks reduces written items to acknowledgements, in the same order.
func ToItemAcks(items []Item) []ItemAck {
	return mapSlice(items, ToItemAck)
}

// ActivityAck is what log_activity returns by default: the stored row's id,
// who and when the server recorded, and the item it was attached to — not the
// body the caller just sent. verbosity=full returns the whole Activity.
type ActivityAck struct {
	ID        string    `json:"id"`
	ItemID    *string   `json:"item_id,omitempty"`
	Kind      string    `json:"kind"`
	Actor     string    `json:"actor"`
	CreatedAt time.Time `json:"created_at"`
}

// ToActivityAck reduces a logged activity to its acknowledgement.
func ToActivityAck(a Activity) ActivityAck {
	return ActivityAck{ID: a.ID, ItemID: a.ItemID, Kind: a.Kind, Actor: a.Actor, CreatedAt: a.CreatedAt}
}

// trunc shortens s to max runes (0 = no limit), appending "…" when it cut.
func trunc(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// briefSummaryMax caps a ProjectBrief summary from list_projects: the first
// sentence, enough to tell projects apart when picking a slug.
const briefSummaryMax = 200

// ToProjectListBriefs reduces full project rows to briefs for list_projects:
// slug, name, status, parent, aliases, and the first summary sentence. No
// instructions — get_project_context delivers those once the slug is known.
func ToProjectListBriefs(ps []store.Project) []ProjectBrief {
	out := make([]ProjectBrief, len(ps))
	for i, p := range ps {
		var aliases []string
		if len(p.Aliases) > 0 {
			aliases = p.Aliases
		}
		out[i] = ProjectBrief{
			Slug: p.Slug, Name: p.Name, Status: p.Status, Parent: p.ParentSlug,
			Domain: briefDomain(p.Domain), Sensitivity: briefSensitivity(p.Sensitivity),
			Aliases: aliases, Summary: trunc(firstSentence(p.Summary), briefSummaryMax),
		}
	}
	return out
}

// firstSentence returns s up to and including its first sentence terminator
// (". ", "! ", "? ", or a newline), or all of s when there is none.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\n"); i >= 0 {
		s = s[:i]
	}
	for i := 0; i+1 < len(s); i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && s[i+1] == ' ' {
			return s[:i+1]
		}
	}
	return s
}

// ItemBrief is the lightest item shape — ref/title/status/priority — for "what's
// next" lists where full item objects would just duplicate tokens.
type ItemBrief struct {
	Ref      string     `json:"ref"`
	Title    string     `json:"title"`
	Status   string     `json:"status"`
	Priority string     `json:"priority"`
	Type     string     `json:"type"`
	DueAt    *time.Time `json:"due_at,omitempty"`
}

func ToItemBrief(i Item) ItemBrief {
	return ItemBrief{Ref: i.Ref, Title: i.Title, Status: i.Status, Priority: i.Priority, Type: i.Type, DueAt: i.DueAt}
}

// ReferenceBrief is a type=reference item as the orient bundle carries it: the
// fact itself (ref, title, body) with none of the work fields — status and
// priority mean nothing for a spec or an account number. Body is truncated in
// compact verbosity (get_item for the rest), full otherwise.
type ReferenceBrief struct {
	Ref   string `json:"ref"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
}

func ToReferenceBriefs(items []store.Item, maxBody int) []ReferenceBrief {
	out := make([]ReferenceBrief, len(items))
	for i, it := range items {
		out[i] = ReferenceBrief{Ref: it.Ref, Title: it.Title, Body: trunc(it.Body, maxBody)}
	}
	return out
}

type Activity struct {
	ID         string         `json:"id"`
	ProjectID  string         `json:"project_id"`
	ItemID     *string        `json:"item_id,omitempty"`
	Kind       string         `json:"kind"`
	Actor      string         `json:"actor"`
	Body       string         `json:"body"`
	Confidence string         `json:"confidence,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	// hit switches MarshalJSON to the search-hit shape (see Activity.Hit);
	// never serialized itself.
	hit activityHit
}

// activityHit is how an activity search hit is trimmed for an agent.
type activityHit uint8

const (
	hitFull           activityHit = iota // the whole row
	hitNoID                              // without the activity uuid
	hitNoIDNorProject                    // also without project_id
)

// Hit marks an activity search hit for lean serialization: without its own
// uuid (no tool takes an activity id), and, when the search was scoped to one
// project, without project_id (the caller named the project). item_id stays:
// it is the handle to the item the note is about (get_item accepts it).
func (a Activity) Hit(projectKnown bool) Activity {
	a.hit = hitNoID
	if projectKnown {
		a.hit = hitNoIDNorProject
	}
	return a
}

// HitActivities marks every activity as a lean search hit.
func HitActivities(as []Activity, projectKnown bool) []Activity {
	return mapSlice(as, func(a Activity) Activity { return a.Hit(projectKnown) })
}

// activityHitJSON is the JSON shape of a lean activity search hit.
type activityHitJSON struct {
	ProjectID  string         `json:"project_id,omitempty"`
	ItemID     *string        `json:"item_id,omitempty"`
	Kind       string         `json:"kind"`
	Actor      string         `json:"actor"`
	Body       string         `json:"body"`
	Confidence string         `json:"confidence,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// MarshalJSON emits the full row unless the activity was marked Hit().
func (a Activity) MarshalJSON() ([]byte, error) {
	if a.hit == hitFull {
		type plain Activity // no methods: avoids recursing into MarshalJSON
		return json.Marshal(plain(a))
	}
	out := activityHitJSON{
		ProjectID: a.ProjectID, ItemID: a.ItemID, Kind: a.Kind, Actor: a.Actor, Body: a.Body,
		Confidence: a.Confidence, Metadata: a.Metadata, CreatedAt: a.CreatedAt,
	}
	if a.hit == hitNoIDNorProject {
		out.ProjectID = ""
	}
	return json.Marshal(out)
}

func ToActivity(a store.Activity) Activity {
	var itemID *string
	if a.ItemID.Valid {
		s := uuid.UUID(a.ItemID.Bytes).String()
		itemID = &s
	}
	confidence := a.Confidence
	if confidence == "unspecified" {
		confidence = "" // omit the default so payloads stay compact
	}
	return Activity{
		ID: a.ID.String(), ProjectID: a.ProjectID.String(), ItemID: itemID, Kind: a.Kind,
		Actor: a.Actor, Body: a.Body, Confidence: confidence, Metadata: toMeta(a.Metadata), CreatedAt: a.CreatedAt,
	}
}

func ToActivities(as []store.Activity) []Activity { return ToActivitiesTrunc(as, 0) }

func ToActivitiesTrunc(as []store.Activity, maxBody int) []Activity {
	out := make([]Activity, len(as))
	for i, a := range as {
		v := ToActivity(a)
		v.Body = trunc(v.Body, maxBody)
		out[i] = v
	}
	return out
}

// ToSearchItemsTrunc converts ranked item search rows into Item DTOs.
func ToSearchItemsTrunc(rows []store.SearchItemsRow, maxBody int) []Item {
	out := make([]Item, len(rows))
	for i, r := range rows {
		out[i] = ToItemTrunc(store.Item{
			ID: r.ID, Ref: r.Ref, ProjectID: r.ProjectID, Type: r.Type, Title: r.Title, Body: r.Body,
			Status: r.Status, Priority: r.Priority, Assignee: r.Assignee, Position: r.Position,
			Source: r.Source, ExternalRef: r.ExternalRef, Tags: r.Tags, Metadata: r.Metadata,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, ClosedAt: r.ClosedAt,
		}, maxBody)
	}
	return out
}

// ToSemanticItemsTrunc converts vector (cosine) search rows into Item DTOs,
// preserving the nearest-neighbour order the query returned them in.
func ToSemanticItemsTrunc(rows []store.SearchItemsSemanticRow, maxBody int) []Item {
	out := make([]Item, len(rows))
	for i, r := range rows {
		out[i] = ToItemTrunc(store.Item{
			ID: r.ID, Ref: r.Ref, ProjectID: r.ProjectID, Type: r.Type, Title: r.Title, Body: r.Body,
			Status: r.Status, Priority: r.Priority, Assignee: r.Assignee, Position: r.Position,
			Source: r.Source, ExternalRef: r.ExternalRef, Tags: r.Tags, Metadata: r.Metadata,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, ClosedAt: r.ClosedAt, Version: r.Version,
			AcceptanceCriteria: r.AcceptanceCriteria,
		}, maxBody)
	}
	return out
}

// ToAnyItemsTrunc converts any-term (coverage-floored OR) FTS rows into Item
// DTOs, preserving coverage-then-rank order.
func ToAnyItemsTrunc(rows []store.SearchItemsAnyRow, maxBody int) []Item {
	out := make([]Item, len(rows))
	for i, r := range rows {
		out[i] = ToItemTrunc(store.Item{
			ID: r.ID, Ref: r.Ref, ProjectID: r.ProjectID, Type: r.Type, Title: r.Title, Body: r.Body,
			Status: r.Status, Priority: r.Priority, Assignee: r.Assignee, Position: r.Position,
			Source: r.Source, ExternalRef: r.ExternalRef, Tags: r.Tags, Metadata: r.Metadata,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, ClosedAt: r.ClosedAt, Version: r.Version,
			AcceptanceCriteria: r.AcceptanceCriteria,
		}, maxBody)
	}
	return out
}

// ToFuzzyItemsTrunc converts trigram fuzzy-search rows into Item DTOs.
func ToFuzzyItemsTrunc(rows []store.SearchItemsFuzzyRow, maxBody int) []Item {
	out := make([]Item, len(rows))
	for i, r := range rows {
		out[i] = ToItemTrunc(store.Item{
			ID: r.ID, Ref: r.Ref, ProjectID: r.ProjectID, Type: r.Type, Title: r.Title, Body: r.Body,
			Status: r.Status, Priority: r.Priority, Assignee: r.Assignee, Position: r.Position,
			Source: r.Source, ExternalRef: r.ExternalRef, Tags: r.Tags, Metadata: r.Metadata,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, ClosedAt: r.ClosedAt, Version: r.Version,
		}, maxBody)
	}
	return out
}

func ToSearchActivitiesTrunc(rows []store.SearchActivityRow, maxBody int) []Activity {
	out := make([]Activity, len(rows))
	for i, r := range rows {
		v := ToActivity(store.Activity{
			ID: r.ID, ProjectID: r.ProjectID, ItemID: r.ItemID, Kind: r.Kind,
			Actor: r.Actor, Body: r.Body, Metadata: r.Metadata, CreatedAt: r.CreatedAt,
		})
		v.Body = trunc(v.Body, maxBody)
		out[i] = v
	}
	return out
}

// ToSemanticActivitiesTrunc converts vector (cosine) activity search rows into
// Activity DTOs, preserving nearest-neighbour order.
func ToSemanticActivitiesTrunc(rows []store.SearchActivitySemanticRow, maxBody int) []Activity {
	out := make([]Activity, len(rows))
	for i, r := range rows {
		v := ToActivity(store.Activity{
			ID: r.ID, ProjectID: r.ProjectID, ItemID: r.ItemID, Kind: r.Kind,
			Actor: r.Actor, Body: r.Body, Metadata: r.Metadata, Confidence: r.Confidence, CreatedAt: r.CreatedAt,
		})
		v.Body = trunc(v.Body, maxBody)
		out[i] = v
	}
	return out
}

// ProjectContext is the compact orient bundle for a single project: its
// agent-maintained summary, open items, recent decisions, and status counts.
type ProjectContext struct {
	Project        Project        `json:"project"`
	OpenItems      []Item         `json:"open_items"`
	RecentActivity []Activity     `json:"recent_activity"`
	Counts         map[string]int `json:"counts,omitempty"`
	// ReadyNext folds in the top unblocked items ("what should I work on") so
	// orient answers "where are we AND what's next" in a single call. Kept as
	// briefs (ref+title) to avoid duplicating full item bodies already in
	// open_items.
	ReadyNext []ItemBrief `json:"ready_next,omitempty"`
	// Reference holds the project's durable facts (type=reference items:
	// specs, account/vehicle details, dossiers). They are excluded from
	// open_items, counts and ready_next — facts are not work — but an agent
	// needs them on orient, so they ride along here.
	Reference []ReferenceBrief `json:"reference,omitempty"`
	// Nudges are short housekeeping prompts (stale in-progress work, a summary
	// that's drifted) — making the cost of NOT logging visible on every orient.
	Nudges []string `json:"nudges,omitempty"`
	// RejectedApproaches surfaces tried-and-abandoned / out-of-scope notes so an
	// agent doesn't rebuild dead work.
	RejectedApproaches []Activity `json:"rejected_approaches,omitempty"`
	// Trust signals on the summary: when it was last written and how much has
	// happened since (high count = treat the summary as stale).
	SummaryUpdatedAt       time.Time `json:"summary_updated_at"`
	ActivitiesSinceSummary int       `json:"activities_since_summary"`
	// Children are the direct sub-projects when this project parents a tree —
	// briefs only; orient into a child for its full bundle.
	Children []ProjectBrief `json:"children,omitempty"`
}

// ProjectBrief is the slim view of a project — tree navigation (drawer chips,
// child listings) and the compact list_projects — enough to decide whether to
// orient into it. Parent and Aliases are set by list_projects only.
type ProjectBrief struct {
	Slug   string  `json:"slug"`
	Name   string  `json:"name"`
	Status string  `json:"status"`
	Parent *string `json:"parent,omitempty"`
	// Domain and Sensitivity are omitted at their defaults (work, normal) so
	// the compact listing only spends tokens on what is unusual.
	Domain      string   `json:"domain,omitempty"`
	Sensitivity string   `json:"sensitivity,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	Summary     string   `json:"summary,omitempty"`
}

// DefaultProjectDomain and DefaultProjectSensitivity mirror the column
// defaults in migrations/00022_project_domain.sql.
const (
	DefaultProjectDomain      = "work"
	DefaultProjectSensitivity = "normal"
)

func briefDomain(d string) string {
	if d == DefaultProjectDomain {
		return ""
	}
	return d
}

func briefSensitivity(s string) string {
	if s == DefaultProjectSensitivity {
		return ""
	}
	return s
}

func ToProjectBriefs(rows []store.ListChildProjectsRow) []ProjectBrief {
	out := make([]ProjectBrief, len(rows))
	for i, r := range rows {
		out[i] = ProjectBrief{
			Slug: r.Slug, Name: r.Name, Status: r.Status, Summary: r.Summary,
			Domain: briefDomain(r.Domain), Sensitivity: briefSensitivity(r.Sensitivity),
		}
	}
	return out
}

// ProjectOverview is one project's slice of the horizontal global view. Top
// items are briefs (ref/title/status/priority/type), not full Items: the global
// view is a map, and an agent drills into a project (get_project_context) or an
// item (get_item) for bodies — full items here multiplied the payload ~5× for
// tokens nobody read.
type ProjectOverview struct {
	Project  Project        `json:"project"`
	Counts   map[string]int `json:"counts,omitempty"`
	TopItems []ItemBrief    `json:"top_items"`
}

// GlobalContext is the "load the map" payload across all active projects.
type GlobalContext struct {
	// Agenda leads the payload: what is due or overdue across every active
	// project in the next week. It is the first thing an agent should read,
	// because dated work expires on the calendar, not on the board.
	Agenda   *Agenda           `json:"agenda,omitempty"`
	Projects []ProjectOverview `json:"projects"`
	// Notices are instance-level lines (e.g. "a newer flightdeck is released")
	// surfaced at orient time, mirroring ProjectContext.Nudges.
	Notices []string `json:"notices,omitempty"`
}

// SearchResults bundles ranked item and activity matches for a FTS query.
type SearchResults struct {
	Query    string     `json:"query"`
	Items    []Item     `json:"items"`
	Activity []Activity `json:"activity"`
}

// ContextImpactEvent is an agent-reported outcome attributed to retrieved
// Flightdeck context. It is evidence for usefulness analysis, not causal proof.
type ContextImpactEvent struct {
	ID                    string    `json:"id"`
	RecordedAt            time.Time `json:"recorded_at"`
	Actor                 string    `json:"actor"`
	SessionID             string    `json:"session_id"`
	Project               string    `json:"project"`
	Item                  *string   `json:"item,omitempty"`
	Effect                string    `json:"effect"`
	Mechanism             string    `json:"mechanism"`
	ContextRefs           []string  `json:"context_refs"`
	Evidence              string    `json:"evidence"`
	EstimatedMinutesDelta *int32    `json:"estimated_minutes_delta,omitempty"`
}

func ToContextImpactEvent(event store.ContextImpactEvent) ContextImpactEvent {
	refs := event.ContextRefs
	if refs == nil {
		refs = []string{}
	}
	return ContextImpactEvent{
		ID: event.ID.String(), RecordedAt: event.RecordedAt, Actor: event.Actor,
		SessionID: event.SessionID, Project: event.Project, Item: event.Item,
		Effect: event.Effect, Mechanism: event.Mechanism, ContextRefs: refs,
		Evidence: event.Evidence, EstimatedMinutesDelta: event.EstimatedMinutesDelta,
	}
}

func ToContextImpactEvents(events []store.ContextImpactEvent) []ContextImpactEvent {
	return mapSlice(events, ToContextImpactEvent)
}

// ItemsPage is a paginated slice of items. NextOffset is non-nil when more rows
// remain — pass it back as the cursor to fetch the following page.
type ItemsPage struct {
	Items      []Item `json:"items"`
	NextOffset *int   `json:"next_offset,omitempty"`
}

// UsageReport summarizes how agents used flightdeck over a window — per-tool
// stats, unused tools, daily volume, top projects, and search quality — so the
// service can be improved from observed behavior.
type UsageReport struct {
	Days        int         `json:"days"`
	Since       time.Time   `json:"since"`
	TotalCalls  int         `json:"total_calls"`
	TotalErrors int         `json:"total_errors"`
	Tools       []ToolUsage `json:"tools"`
	// UnusedTools are registered tools with zero calls in the window —
	// candidates for removal, or a sign agents don't know they exist.
	UnusedTools []string       `json:"unused_tools,omitempty"`
	TopProjects []ProjectCalls `json:"top_projects,omitempty"`
	// Actors breaks the window down by caller. The actor is the API key's
	// name (the Squawk-authenticated public connector reports as
	// "claude-connector"), so one key per client or device gives per-device
	// usage for free.
	Actors []ActorUsage `json:"actors,omitempty"`
	// Sessions classifies MCP sessions by whether they read context before
	// writing — the measured (not inferred) orient rate.
	Sessions     SessionUsage `json:"sessions"`
	Daily        []DayCalls   `json:"daily,omitempty"`
	RecentErrors []ToolError  `json:"recent_errors,omitempty"`
	Search       SearchUsage  `json:"search"`
	// ContextEffectiveness summarizes explicitly reported outcomes. It does not
	// infer benefit from tool calls or claim a causal effect.
	ContextEffectiveness ContextEffectiveness `json:"context_effectiveness"`
	// Coverage reports how much of the corpus is actually embedded — the ceiling
	// on what semantic search can ever return.
	Coverage EmbeddingCoverage `json:"embedding_coverage"`
}

// ContextEffectiveness aggregates distinct (actor, session_id) pairs with
// overlapping categories allowed for sessions that report mixed outcomes.
type ContextEffectiveness struct {
	MeasurementBasis             string  `json:"measurement_basis"`
	ReportedSessions             int     `json:"reported_sessions"`
	HelpfulSessions              int     `json:"helpful_sessions"`
	NeutralSessions              int     `json:"neutral_sessions"`
	HarmfulSessions              int     `json:"harmful_sessions"`
	ContributionRate             float64 `json:"contribution_rate"`
	PreventedErrorSessions       int     `json:"prevented_error_sessions"`
	PreventedErrorRate           float64 `json:"prevented_error_rate"`
	DuplicateWorkAvoidedSessions int     `json:"duplicate_work_avoided_sessions"`
	DuplicateWorkAvoidanceRate   float64 `json:"duplicate_work_avoidance_rate"`
	HarmRate                     float64 `json:"harm_rate"`
	EstimatedMinutesNet          int     `json:"estimated_minutes_net"`
}

// EmbeddingCoverage is the semantic tier's backfill health. A low embedded
// fraction (or a growing failed count) explains a semantic tier that rescues
// nothing regardless of tuning.
type EmbeddingCoverage struct {
	ItemsTotal       int `json:"items_total"`
	ItemsEmbedded    int `json:"items_embedded"`
	ItemsFailed      int `json:"items_failed"`
	ActivityTotal    int `json:"activity_total"`
	ActivityEmbedded int `json:"activity_embedded"`
}

// ToolUsage is one tool's stats. AvgResultKB approximates the token cost an
// agent pays per call.
type ToolUsage struct {
	Tool        string    `json:"tool"`
	Calls       int       `json:"calls"`
	Errors      int       `json:"errors,omitempty"`
	P50Ms       float64   `json:"p50_ms"`
	P95Ms       float64   `json:"p95_ms"`
	AvgResultKB float64   `json:"avg_result_kb"`
	LastUsed    time.Time `json:"last_used"`
}

type ProjectCalls struct {
	Project string `json:"project"`
	Calls   int    `json:"calls"`
}

// ActorUsage is one caller's behavior over the window. OrientCalls vs
// WriteCalls shows whether that client reads context before it writes;
// TopTools is its five most-used tools, most-used first.
type ActorUsage struct {
	Actor       string    `json:"actor"`
	Calls       int       `json:"calls"`
	Errors      int       `json:"errors"`
	OrientCalls int       `json:"orient_calls"`
	WriteCalls  int       `json:"write_calls"`
	SearchCalls int       `json:"search_calls"`
	P50Ms       float64   `json:"p50_ms"`
	AvgResultKB float64   `json:"avg_result_kb"`
	TopTools    []string  `json:"top_tools"`
	FirstUsed   time.Time `json:"first_used"`
	LastUsed    time.Time `json:"last_used"`
}

type DayCalls struct {
	Day    string `json:"day"`
	Calls  int    `json:"calls"`
	Errors int    `json:"errors,omitempty"`
}

type ToolError struct {
	Tool  string    `json:"tool"`
	Error string    `json:"error"`
	At    time.Time `json:"at"`
}

// SessionUsage groups MCP tool calls by transport session. Oriented sessions
// called get_project_context / get_global_context before (or without) any
// write; WroteWithoutOrient sessions wrote first. REST calls carry no session
// and are excluded. ReadContext is the wider set that read anything (orient
// tools, get_item, list_items, search). ImpactReported counts sessions that
// called record_context_impact; ImpactCalls counts the calls, so a gap between
// the two is sessions reporting more than once.
type SessionUsage struct {
	Sessions           int `json:"sessions"`
	Oriented           int `json:"oriented"`
	WroteWithoutOrient int `json:"wrote_without_orient"`
	ReadContext        int `json:"read_context"`
	ImpactReported     int `json:"impact_reported"`
	// ReportedWithoutRead is reporting sessions that never read any context:
	// their report rates nothing and is excluded from ImpactCoverage.
	ReportedWithoutRead int     `json:"reported_without_read"`
	ImpactCalls         int     `json:"impact_calls"`
	OrientRate          float64 `json:"orient_rate"`
	// ImpactCoverage is (impact_reported - reported_without_read) / read_context:
	// of the sessions that read context, how many reported an outcome. Bounded
	// to [0,1] by construction. Low coverage means the context_effectiveness
	// block rests on a thin sample.
	ImpactCoverage float64 `json:"impact_coverage"`
	AvgCalls       float64 `json:"avg_calls"`
}

// SearchUsage reports search quality: zero-result queries are recall gaps;
// rescues count searches where a fallback tier saved a lexical miss.
type SearchUsage struct {
	Searches   int `json:"searches"`
	ZeroResult int `json:"zero_result"`
	// FtsAnyRescues: AND-FTS found nothing but the coverage-floored any-term
	// tier did — the multi-word natural-language queries it exists for.
	FtsAnyRescues     int      `json:"fts_any_rescues"`
	SemanticRescues   int      `json:"semantic_rescues"`
	TrigramRescues    int      `json:"trigram_rescues"`
	AvgReturned       float64  `json:"avg_returned"`
	ZeroResultQueries []string `json:"zero_result_queries,omitempty"`
}
