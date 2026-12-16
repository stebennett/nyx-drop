package server

import (
	"errors"
	"net/http"

	"nyx-drop/internal/slug"
	"nyx-drop/internal/store"
)

func (s *siteRoutes) update(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !slug.Valid(id) {
		writeAPIError(w, http.StatusNotFound, "site not found")
		return
	}
	result, uploaded, work, err := s.stageUpload(w, r)
	if err != nil {
		s.createError(w, err)
		return
	}
	defer s.cleanStaging(work)
	unlock := s.locks.Lock(id)
	row, err := s.updates.Replace(r.Context(), id, result.Dir, result.SizeBytes, result.FileCount, s.deps.Clock.Now, s.deps.Config.TTL)
	unlock()
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "site not found")
		return
	}
	if err != nil {
		s.createError(w, err)
		return
	}
	s.deps.Metrics.SitesUpdated.Inc()
	s.deps.Metrics.UploadBytes.Add(float64(uploaded))
	s.deps.Logger.Info("site updated", "id", id, "expires_at", row.ExpiresAt, "size_bytes", row.SizeBytes, "file_count", row.FileCount)
	writeJSON(w, http.StatusOK, createdSite{row.ID, s.deps.Config.SiteURL(row.ID), row.ExpiresAt})
}
