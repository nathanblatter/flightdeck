package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"flightdeck/internal/store"
)

// optStr returns a *string for a query param, nil when absent/empty.
func optStr(q url.Values, key string) *string {
	if v := q.Get(key); v != "" {
		return &v
	}
	return nil
}

// optUUID parses a uuid query param into a nullable pgtype.UUID.
func optUUID(q url.Values, key string) (pgtype.UUID, error) {
	return pgUUIDFromPtr(optStr(q, key))
}

// optTime parses an RFC3339 timestamp query param into *time.Time.
func optTime(q url.Values, key string) (*time.Time, error) {
	v := q.Get(key)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// optInt32 parses an int query param into *int32.
func optInt32(q url.Values, key string) (*int32, error) {
	v := q.Get(key)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, err
	}
	n32 := int32(n)
	return &n32, nil
}

// pgUUIDFromPtr parses an optional uuid string into a nullable pgtype.UUID.
func pgUUIDFromPtr(s *string) (pgtype.UUID, error) {
	if s == nil || *s == "" {
		return pgtype.UUID{}, nil
	}
	id, err := uuid.Parse(*s)
	if err != nil {
		return pgtype.UUID{}, err
	}
	return store.PgUUID(id), nil
}

// projectFilter reads a list endpoint's optional project filter: ?project_id=
// (a uuid) or, when that is absent, ?project= (a slug, as a convenience). On a
// malformed id or an unknown slug it writes the error response and reports
// ok=false; no filter at all is ok with an invalid (NULL) uuid.
func (s *Server) projectFilter(w http.ResponseWriter, r *http.Request) (projectID pgtype.UUID, ok bool) {
	q := r.URL.Query()
	projectID, err := optUUID(q, "project_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid project_id")
		return pgtype.UUID{}, false
	}
	if slug := q.Get("project"); slug != "" && !projectID.Valid {
		p, err := s.St.GetProjectBySlug(r.Context(), slug)
		if err != nil {
			writeDBError(w, err)
			return pgtype.UUID{}, false
		}
		projectID = store.PgUUID(p.ID)
	}
	return projectID, true
}

// deleteByID serves the DELETE /<things>/{id} routes: parse the path uuid
// (400 with badID when malformed), run del, and answer 204.
func (s *Server) deleteByID(w http.ResponseWriter, r *http.Request, badID string, del func(context.Context, uuid.UUID) error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, badID)
		return
	}
	if err := del(r.Context(), id); err != nil {
		writeDBError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
