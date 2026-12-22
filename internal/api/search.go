package api

import (
	"net/http"

	"flightdeck/internal/dto"
)

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := q.Get("q")
	if query == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}
	projectID, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	items, acts, info, err := s.Svc.SearchSmart(r.Context(), query, projectID, optStr(q, "type"), nil, 0, 0)
	if err != nil {
		writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.SearchResults{
		Query:    query,
		Items:    items,
		Activity: acts,
		Notices:  info.Notices(),
	})
}
