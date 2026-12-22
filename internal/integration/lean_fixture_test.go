package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"flightdeck/internal/service"
	"flightdeck/internal/store"
)

// The payload fixture mirrors what the 2026-12 perf audit measured on real
// projects (flightdeck-119, flightdeck-122): items of about 1 KB each in a
// compact list (a ~100-character title, a body several times the 280-rune
// truncation, a 4-line acceptance checklist, three tags) and decision notes of
// several hundred characters. It is deterministic, so byte budgets measured on
// it are comparable from one commit to the next.
const (
	fixtureItems      = 50
	fixtureActivities = 26
	fixtureQuery      = "backup disk space nas"
)

func fixtureBody(i int) string {
	return fmt.Sprintf("Audit pass %d. The nightly backup job writes to the nas and nothing checks free disk space before it starts. ", i) +
		strings.Repeat("Evidence: the job log shows the dump growing week over week while the volume it lands on does not; the rotation keeps fourteen copies. ", 5) +
		"Suggested change: measure before the dump, fail loudly, and move cold copies off the box."
}

func fixtureCriteria() json.RawMessage {
	return json.RawMessage(`[{"text":"Before: free space and dump size recorded for seven days","done":true},` +
		`{"text":"The job refuses to start under the free-space floor","done":false},` +
		`{"text":"A failed run texts the owner once, not every retry","done":false},` +
		`{"text":"After: seven days with no run started under the floor","done":false}]`)
}

// seedPayloadFixture creates project "fx" with fixtureItems items and
// fixtureActivities free-standing notes, all matching fixtureQuery lexically.
func seedPayloadFixture(t testing.TB, st *store.Store, svc *service.Service) store.Project {
	t.Helper()
	ctx := context.Background()
	p := mkProject(t, st, "fx")
	// Nine items in ten are filed by agents; the rest come from intake.
	sources := []string{"agent", "agent", "agent", "agent", "agent", "agent", "agent", "agent", "agent", "bug_reporter"}
	types := []string{"task", "bug", "idea"}
	prios := []string{"med", "high", "low"}
	for i := 0; i < fixtureItems; i++ {
		typ, prio := types[i%len(types)], prios[i%len(prios)]
		body := fixtureBody(i)
		params := store.CreateItemParams{
			ProjectID: p.ID, Type: &typ, Priority: &prio, Source: &sources[i%len(sources)],
			Title:              fmt.Sprintf("Backup job %02d fills the nas: no disk space check before the nightly dump starts", i),
			Body:               &body,
			Tags:               []string{"perf-audit-2026-12", "backup", "latency"},
			AcceptanceCriteria: fixtureCriteria(),
		}
		if i%10 == 0 {
			due := time.Date(2027, 1, 15, 23, 59, 59, 0, time.UTC)
			params.DueAt = &due
		}
		mkItem(t, svc, params, "tester")
	}
	for i := 0; i < fixtureActivities; i++ {
		kind, actor := "decision", "tester"
		body := fmt.Sprintf("Decision %d: keep the backup on the nas but check disk space first. ", i) +
			strings.Repeat("Why: a full volume took every container down, and the dump is the largest single writer on the box. ", 4)
		if _, err := svc.LogActivity(ctx, store.CreateActivityParams{
			ProjectID: p.ID, Kind: &kind, Actor: &actor, Body: &body,
		}); err != nil {
			t.Fatalf("seed activity: %v", err)
		}
	}
	return p
}

// toolText returns the single JSON text block of a tool result.
func toolText(t testing.TB, res *mcpsdk.CallToolResult) string {
	t.Helper()
	text, ok := res.Content[0].(*mcpsdk.TextContent)
	if !ok {
		t.Fatalf("want TextContent, got %T", res.Content[0])
	}
	return text.Text
}

var (
	uuidRE = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	timeRE = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})"`)
)

// normalizeJSON replaces the values that differ from run to run (uuids and
// timestamps) so a response can be compared with a golden string.
func normalizeJSON(s string) string {
	s = uuidRE.ReplaceAllString(s, "UUID")
	return timeRE.ReplaceAllString(s, `"TIME"`)
}
