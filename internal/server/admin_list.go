package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"nyx-drop/internal/config"
	"nyx-drop/internal/store"
)

const (
	defaultAdminPage    = 1
	defaultAdminPerPage = 50
	maxAdminPerPage     = 200
)

type adminListSite struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Permanent bool      `json:"permanent"`
	Expired   bool      `json:"expired"`
	SizeBytes int64     `json:"size_bytes"`
	FileCount int       `json:"file_count"`
	Source    string    `json:"source"`
}

type adminListResponse struct {
	Sites   []adminListSite `json:"sites"`
	Page    int             `json:"page"`
	PerPage int             `json:"per_page"`
	Total   int             `json:"total"`
}

func (a *adminAuth) listSites(d *store.DB, cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params, err := parseAdminListParams(r)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid query parameter: "+err.Error())
			return
		}
		if d == nil {
			writeAdminError(w, http.StatusInternalServerError, "internal error")
			return
		}
		rows, total, err := d.List(r.Context(), params)
		if err != nil {
			a.log.Error("list admin sites", "error", err)
			writeAdminError(w, http.StatusInternalServerError, "internal error")
			return
		}
		now := a.clock.Now()
		response := adminListResponse{
			Sites:   make([]adminListSite, 0, len(rows)),
			Page:    params.Page,
			PerPage: params.PerPage,
			Total:   total,
		}
		for _, row := range rows {
			response.Sites = append(response.Sites, adminListSite{
				ID: row.ID, URL: cfg.SiteURL(row.ID), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
				ExpiresAt: row.ExpiresAt, Permanent: row.Permanent,
				Expired:   !row.Permanent && !now.Before(row.ExpiresAt),
				SizeBytes: row.SizeBytes, FileCount: row.FileCount, Source: row.Source,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	}
}

func parseAdminListParams(r *http.Request) (store.ListParams, error) {
	q := r.URL.Query()
	p := store.ListParams{Page: defaultAdminPage, PerPage: defaultAdminPerPage, Sort: "created", Order: "desc"}
	parseInt := func(name string, dest *int) error {
		values, ok := q[name]
		if !ok {
			return nil
		}
		if len(values) != 1 || values[0] == "" {
			return adminQueryError(name)
		}
		v, err := strconv.Atoi(values[0])
		if err != nil || v < 1 {
			return adminQueryError(name)
		}
		*dest = v
		return nil
	}
	if err := parseInt("page", &p.Page); err != nil {
		return store.ListParams{}, err
	}
	if err := parseInt("per_page", &p.PerPage); err != nil {
		return store.ListParams{}, err
	}
	if p.PerPage > maxAdminPerPage {
		p.PerPage = maxAdminPerPage
	}
	for _, field := range []struct {
		name string
		dest *string
		ok   func(string) bool
	}{
		{"sort", &p.Sort, func(v string) bool { return v == "name" || v == "created" || v == "expires" }},
		{"order", &p.Order, func(v string) bool { return v == "asc" || v == "desc" }},
	} {
		values, present := q[field.name]
		if !present {
			continue
		}
		if len(values) != 1 || !field.ok(values[0]) {
			return store.ListParams{}, adminQueryError(field.name)
		}
		*field.dest = values[0]
	}
	if values, present := q["q"]; present {
		if len(values) != 1 {
			return store.ListParams{}, adminQueryError("q")
		}
		p.Query = values[0]
	}
	return p, nil
}

type adminQueryError string

func (e adminQueryError) Error() string { return string(e) }
