package service

import (
	"encoding/json"
	"errors"
	"testing"

	"flightdeck/internal/store"
)

func TestCheckClose(t *testing.T) {
	unmet := json.RawMessage(`[{"text":"a","done":true},{"text":"b"}]`)
	met := json.RawMessage(`[{"text":"a","done":true}]`)
	cases := []struct {
		name     string
		from, to string
		criteria json.RawMessage
		refused  bool
	}{
		{"into done with unmet", "todo", "done", unmet, true},
		{"into done all met", "todo", "done", met, false},
		{"into done no criteria", "todo", "done", nil, false},
		{"into done empty list", "todo", "done", json.RawMessage(`[]`), false},
		{"into done malformed criteria", "todo", "done", json.RawMessage(`{"x":1}`), false},
		{"wontfix with unmet", "todo", "wontfix", unmet, false},
		{"done to done with unmet", "done", "done", unmet, false},
		{"reopen with unmet", "done", "todo", unmet, false},
		{"other move with unmet", "backlog", "in_progress", unmet, false},
	}
	for _, c := range cases {
		prev := store.Item{Ref: "x-1", Status: c.from}
		next := store.Item{Ref: "x-1", Status: c.to, AcceptanceCriteria: c.criteria}
		err := checkClose(prev, next)
		if got := errors.Is(err, ErrUnmetCriteria); got != c.refused {
			t.Errorf("%s: refused=%v (err %v), want %v", c.name, got, err, c.refused)
		}
	}
}

func TestUnmetCriteriaErrorText(t *testing.T) {
	err := requireCriteriaMet(store.Item{
		Ref:                "alpha-7",
		AcceptanceCriteria: json.RawMessage(`[{"text":"tests pass","done":true},{"text":"say \"hi\""},{"text":"CI green"}]`),
	})
	want := `cannot mark alpha-7 done: 2 of 3 acceptance criteria unmet: "say \"hi\""; "CI green". ` +
		`Tick each one done in acceptance_criteria (the same update may also set status=done), or set status=wontfix if it will not be done.`
	if err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %s", err, want)
	}
}
