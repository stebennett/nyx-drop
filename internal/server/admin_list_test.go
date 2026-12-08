package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"nyx-drop/internal/auth"
	"nyx-drop/internal/clock"
	"nyx-drop/internal/config"
	"nyx-drop/internal/metrics"
	"nyx-drop/internal/store"
)

func adminListFixture(t *testing.T) (http.Handler, *store.DB, *clock.Fake, *config.Config) {
	t.Helper()
	cfg := siteConfig(t)
	cfg.GitHubClientID = testOAuthClient
	cfg.GitHubClientSecret = testOAuthSecret
	cfg.AdminGitHubUser = "octocat"
	cfg.SessionSecret = testSessionKey
	clk := clock.NewFake(time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC))
	db, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reg := prometheus.NewRegistry()
	h, err := New(Deps{
		Config: cfg, Clock: clk, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: metrics.New(reg), Registry: reg, Health: store.Readiness(db, cfg.DataDir), Store: db,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, db, clk, cfg
}

func adminListRequest(t *testing.T, cfg *config.Config, clk clock.Clock, path string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "https://"+testBaseDomain+path, nil)
	token := auth.NewSigner(cfg.SessionSecret).SignSession(cfg.AdminGitHubUser, clk.Now().Add(time.Hour))
	r.AddCookie(&http.Cookie{Name: "__Host-session", Value: token})
	return r
}

func seedAdminSite(t *testing.T, db *store.DB, s store.Site) {
	t.Helper()
	if err := db.Create(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if s.Permanent {
		if err := db.SetPermanent(context.Background(), s.ID, true, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdminSiteListAPI(t *testing.T) {
	h, db, clk, cfg := adminListFixture(t)
	now := clk.Now()
	seedAdminSite(t, db, store.Site{ID: "alpha", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-30 * time.Minute), ExpiresAt: now.Add(-time.Nanosecond), SizeBytes: 1024, FileCount: 2, Source: "api"})
	seedAdminSite(t, db, store.Site{ID: "bravo", CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), SizeBytes: 2048, FileCount: 3, Source: "web"})
	seedAdminSite(t, db, store.Site{ID: "permanent", CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour), Permanent: true, SizeBytes: 4096, FileCount: 4, Source: "api"})

	decode := func(path string) struct {
		Sites []struct {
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
		} `json:"sites"`
		Page    int `json:"page"`
		PerPage int `json:"per_page"`
		Total   int `json:"total"`
	} {
		t.Helper()
		w := record(h, adminListRequest(t, cfg, clk, path))
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("GET %s = %d %s", path, w.Code, w.Body.String())
		}
		var response struct {
			Sites []struct {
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
			} `json:"sites"`
			Page    int `json:"page"`
			PerPage int `json:"per_page"`
			Total   int `json:"total"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}

	got := decode("/api/admin/sites")
	if got.Page != 1 || got.PerPage != 50 || got.Total != 3 || len(got.Sites) != 3 || got.Sites[0].ID != "alpha" || !got.Sites[0].Expired || got.Sites[0].URL != cfg.SiteURL("alpha") || got.Sites[0].SizeBytes != 1024 || got.Sites[0].FileCount != 2 || got.Sites[0].Source != "api" || !got.Sites[2].Permanent || got.Sites[2].Expired {
		t.Fatalf("default response = %+v", got)
	}

	got = decode("/api/admin/sites?sort=expires&order=asc&per_page=1&page=2")
	if got.Total != 3 || got.Page != 2 || got.PerPage != 1 || len(got.Sites) != 1 || got.Sites[0].ID != "bravo" {
		t.Fatalf("expiry page = %+v", got)
	}
	got = decode("/api/admin/sites?sort=expires&order=desc")
	if len(got.Sites) != 3 || got.Sites[0].ID != "bravo" || got.Sites[1].ID != "alpha" || got.Sites[2].ID != "permanent" {
		t.Fatalf("permanent site must sort last by expiry = %+v", got)
	}
	got = decode("/api/admin/sites?q=AVO&sort=name&order=asc")
	if got.Total != 1 || len(got.Sites) != 1 || got.Sites[0].ID != "bravo" {
		t.Fatalf("case-insensitive search = %+v", got)
	}
	got = decode("/api/admin/sites?per_page=999")
	if got.PerPage != 200 {
		t.Fatalf("per_page cap = %d, want 200", got.PerPage)
	}

	for _, tc := range []struct{ query, name string }{
		{"page=0", "page"}, {"per_page=0", "per_page"}, {"sort=bad", "sort"}, {"order=bad", "order"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := record(h, adminListRequest(t, cfg, clk, "/api/admin/sites?"+tc.query))
			if w.Code != http.StatusBadRequest || w.Body.String() != "{\"error\":\"invalid query parameter: "+tc.name+"\"}\n" {
				t.Fatalf("GET %s = %d %s", tc.query, w.Code, w.Body)
			}
		})
	}
}

func TestAdminListEmbeddedUI(t *testing.T) {
	h, db, clk, cfg := adminListFixture(t)
	now := clk.Now()
	seedAdminSite(t, db, store.Site{ID: "visible-site", CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Source: "web"})

	page := record(h, adminListRequest(t, cfg, clk, "/admin"))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "/static/app.css") || !strings.Contains(page.Body.String(), "/static/admin.js") || !strings.Contains(page.Body.String(), "Search sites") {
		t.Fatalf("admin page = %d %s", page.Code, page.Body)
	}
	for _, asset := range []string{"/static/app.css", "/static/admin.js"} {
		w := record(h, httptest.NewRequest(http.MethodGet, "https://"+testBaseDomain+asset, nil))
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Fatalf("asset %s = %d %q", asset, w.Code, w.Body.String())
		}
		if asset == "/static/admin.js" && (!strings.Contains(w.Body.String(), "dataset.sort") || !strings.Contains(w.Body.String(), "state.set(\"q\"") || !strings.Contains(w.Body.String(), "Math.ceil(data.total / data.per_page)") || !strings.Contains(w.Body.String(), "function moon(site)") || !strings.Contains(w.Body.String(), "svg.classList.add(\"star\")") || !strings.Contains(w.Body.String(), "svg.classList.add(\"dark\")") || !strings.Contains(w.Body.String(), "new Date(site.updated_at)")) {
			t.Fatalf("admin UI asset is missing table behavior or lifetime-moon rendering")
		}
	}
	api := record(h, adminListRequest(t, cfg, clk, "/api/admin/sites?q=visible"))
	if api.Code != http.StatusOK || !strings.Contains(api.Body.String(), "visible-site") {
		t.Fatalf("embedded UI backing row = %d %s", api.Code, api.Body)
	}
}

func TestAdminSiteListLiteralSearchAndDuplicateQueries(t *testing.T) {
	h, db, clk, cfg := adminListFixture(t)
	now := clk.Now()
	seedAdminSite(t, db, store.Site{ID: `literal%_\site`, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Source: "api"})
	for _, query := range []string{"q=%", "q=_", `q=%5C`} {
		w := record(h, adminListRequest(t, cfg, clk, "/api/admin/sites?"+query))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":1`) {
			t.Fatalf("literal search %q = %d %s", query, w.Code, w.Body)
		}
	}
	for _, query := range []string{"sort=name&sort=created", "q=one&q=two"} {
		w := record(h, adminListRequest(t, cfg, clk, "/api/admin/sites?"+query))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("duplicate parameter %q = %d %s", query, w.Code, w.Body)
		}
	}
}
