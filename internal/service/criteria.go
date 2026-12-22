package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"flightdeck/internal/dto"
	"flightdeck/internal/store"
)

// ErrUnmetCriteria is returned when a write would move an item into done
// while one of its acceptance criteria is still unmet (flightdeck-128). The
// concrete error is an *UnmetCriteriaError naming the criteria; match it with
// errors.Is(err, ErrUnmetCriteria).
var ErrUnmetCriteria = errors.New("acceptance criteria unmet")

// UnmetCriteriaError is the refusal itself: which item, and the text of each
// criterion still owed, so the caller knows exactly what is missing.
type UnmetCriteriaError struct {
	Ref   string
	Unmet []string
	Total int
}

func (e *UnmetCriteriaError) Error() string {
	quoted := make([]string, len(e.Unmet))
	for i, c := range e.Unmet {
		quoted[i] = strconv.Quote(c)
	}
	return fmt.Sprintf("cannot mark %s done: %d of %d acceptance criteria unmet: %s. "+
		"Tick each one done in acceptance_criteria (the same update may also set status=done), "+
		"or set status=wontfix if it will not be done.",
		e.Ref, len(e.Unmet), e.Total, strings.Join(quoted, "; "))
}

func (e *UnmetCriteriaError) Unwrap() error { return ErrUnmetCriteria }

// requireCriteriaMet refuses an item whose checklist still has an unmet
// criterion. Callers run it on the row as written (after the UPDATE or INSERT,
// before commit), so a single write that ticks the last criterion and sets
// done passes, and a refusal rolls the whole transaction back.
func requireCriteriaMet(it store.Item) error {
	unmet, total := dto.UnmetCriteria(it.AcceptanceCriteria)
	if len(unmet) == 0 {
		return nil
	}
	return &UnmetCriteriaError{Ref: it.Ref, Unmet: unmet, Total: total}
}

// checkClose applies requireCriteriaMet to transitions into done only: an
// item already done stays editable (a note, a tag, even unticking a
// criterion), and wontfix or any other status move is never refused. Items
// closed before the rule existed are left as they are.
func checkClose(prev, next store.Item) error {
	if !closedByWrite(prev, next) {
		return nil
	}
	return requireCriteriaMet(next)
}
