package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nyx-drop/internal/auth"
	"nyx-drop/internal/clock"
	"nyx-drop/internal/lock"
	"nyx-drop/internal/reaper"
	"nyx-drop/internal/store"
	"nyx-drop/internal/update"
)

type adminActionsFixture struct {
	h       http.Handler
	db      *store.DB
	clock   *clock.Fake
	locks   *lock.Sites
	reap    *reaper.Reaper
	id      string
	dataDir string
	origin  string
}

func newAdminActionsFixture(t *testing.T) adminActionsFixture {
	t.Helper()
	cfg := siteConfig(t)
	cfg.AdminGitHubUser = "octocat"
	cfg.SessionSecret = testSessionKey
	clk := clock.NewFake(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	db, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	locks := &lock.Sites{}
	updates, err := update.New(db, cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	deps := siteDeps(cfg, clk, db)
	deps.Locks, deps.Updates = locks, updates
	h, err := New(deps)
	if err != nil {
		t.Fatal(err)
	}
	r := reaper.New(reaper.Deps{Store: db, DataDir: cfg.DataDir, Clock: clk, Locks: locks, Metrics: deps.Metrics, Logger: deps.Logger, RecoverUpdates: updates.Recover, SettleUpdate: updates.Settle})
	if err := r.Startup(context.Background()); err != nil {
		t.Fatal(err)
	}
	body, ct := multipartBody(t, archive(t, zipEntry{"bundle/index.html", "old", 0}, zipEntry{"bundle/assets/app.css", "style", 0}), "file")
	w := record(h, uploadRequest(body, ct, "Bearer "+testUploadToken))
	if w.Code != 201 {
		t.Fatalf("create=%d %s", w.Code, w.Body)
	}
	var site createdSite
	if err := json.Unmarshal(w.Body.Bytes(), &site); err != nil {
		t.Fatal(err)
	}
	return adminActionsFixture{h, db, clk, locks, r, site.ID, cfg.DataDir, cfg.ExternalOrigin()}
}

func (f adminActionsFixture) request(method, path string, origin string) *http.Request {
	r := httptest.NewRequest(method, f.origin+path, nil)
	r.AddCookie(&http.Cookie{Name: "__Host-session", Value: auth.NewSigner(testSessionKey).SignSession("octocat", f.clock.Now().Add(time.Hour))})
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return r
}
func (f adminActionsFixture) action(method, suffix, origin string) *httptest.ResponseRecorder {
	return record(f.h, f.request(method, "/api/admin/sites/"+f.id+suffix, origin))
}
func TestAdminPermanenceRescueAndFreshTTL(t *testing.T) {
	f := newAdminActionsFixture(t)
	f.clock.Advance(time.Hour)
	if w := siteGET(f.h, f.id); w.Code != 404 {
		t.Fatalf("expired host=%d", w.Code)
	}
	w := f.action(http.MethodPost, "/permanent", f.origin)
	if w.Code != 200 || w.Body.String() != "{\"id\":\""+f.id+"\",\"permanent\":true}\n" {
		t.Fatalf("rescue=%d %s", w.Code, w.Body)
	}
	if w := f.action(http.MethodPost, "/permanent", f.origin); w.Code != 200 {
		t.Fatalf("idempotent set=%d", w.Code)
	}
	if err := f.reap.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := siteGET(f.h, f.id); w.Code != 200 {
		t.Fatalf("rescue lost=%d", w.Code)
	}
	f.clock.Advance(2 * time.Hour)
	firstExpiry := f.clock.Now().Add(time.Hour)
	for _, repeat := range []bool{false, true} {
		w := f.action(http.MethodDelete, "/permanent", f.origin)
		if w.Code != 200 {
			t.Fatalf("unset=%d %s", w.Code, w.Body)
		}
		row, err := f.db.Get(context.Background(), f.id)
		if err != nil || row.Permanent || !row.ExpiresAt.Equal(firstExpiry) {
			t.Fatalf("idempotent unset repeat=%v: %+v %v", repeat, row, err)
		}
		f.clock.Advance(time.Minute)
	}
	if w := f.action(http.MethodPost, "/permanent", f.origin); w.Code != 200 {
		t.Fatalf("set again=%d", w.Code)
	}
	if w := f.action(http.MethodDelete, "/permanent", f.origin); w.Code != 200 {
		t.Fatalf("fresh unset=%d", w.Code)
	}
	row, err := f.db.Get(context.Background(), f.id)
	if err != nil || !row.ExpiresAt.Equal(f.clock.Now().Add(time.Hour)) {
		t.Fatalf("fresh TTL after transition: %+v %v", row, err)
	}
	f.clock.Advance(time.Hour)
	if err := f.reap.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := f.action(http.MethodPost, "/permanent", f.origin); w.Code != 404 {
		t.Fatalf("reaper-won rescue=%d", w.Code)
	}
	if w := f.action(http.MethodGet, "/download", ""); w.Code != 404 {
		t.Fatalf("reaper-won download=%d", w.Code)
	}
}

func TestAdminDeleteAndOrigin(t *testing.T) {
	f := newAdminActionsFixture(t)
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		w := f.action(method, "/permanent", "https://other.example")
		if w.Code != 403 {
			t.Fatalf("cross-origin %s=%d", method, w.Code)
		}
	}
	if w := f.action(http.MethodDelete, "", "https://other.example"); w.Code != 403 {
		t.Fatalf("cross-origin delete=%d", w.Code)
	}
	if w := f.action(http.MethodDelete, "", f.origin); w.Code != 204 {
		t.Fatalf("delete=%d %s", w.Code, w.Body)
	}
	if w := siteGET(f.h, f.id); w.Code != 404 {
		t.Fatalf("deleted host=%d", w.Code)
	}
	if _, err := f.db.Get(context.Background(), f.id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("row after delete=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.dataDir, "sites", f.id)); !os.IsNotExist(err) {
		t.Fatalf("files after delete=%v", err)
	}
	if w := f.action(http.MethodDelete, "", f.origin); w.Code != 404 {
		t.Fatalf("repeated delete=%d", w.Code)
	}
	if w := f.action(http.MethodPost, "/permanent", f.origin); w.Code != 404 {
		t.Fatalf("permanent after delete=%d", w.Code)
	}
	w := record(f.h, httptest.NewRequest("GET", f.origin+"/metrics", nil))
	if !strings.Contains(w.Body.String(), "sites_deleted_total 1\n") {
		t.Fatalf("missing metric: %s", w.Body.String())
	}
}

func TestAdminDownloadSnapshotAndMissing(t *testing.T) {
	f := newAdminActionsFixture(t)
	w := f.action(http.MethodGet, "/download", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" || w.Header().Get("Content-Disposition") != "attachment; filename=\""+f.id+".zip\"" {
		t.Fatalf("download=%d %v %s", w.Code, w.Header(), w.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, file := range zr.File {
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		got[file.Name] = string(data)
	}
	if got["index.html"] != "old" || got["assets/app.css"] != "style" || len(got) != 2 {
		t.Fatalf("contents=%v", got)
	}
	entries, err := os.ReadDir(filepath.Join(f.dataDir, "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary archives=%v %v", entries, err)
	}
	if w := f.action(http.MethodDelete, "", f.origin); w.Code != 204 {
		t.Fatalf("delete=%d", w.Code)
	}
	if w := f.action(http.MethodGet, "/download", ""); w.Code != 404 {
		t.Fatalf("missing download=%d", w.Code)
	}
}

func TestAdminDownloadCompletedArchiveSurvivesUpdateAndReap(t *testing.T) {
	f := newAdminActionsFixture(t)
	// A slow response blocks after headers, proving snapshot lock is released
	// and the completed archive remains readable while PUT and reap proceed.
	entered, release := make(chan struct{}), make(chan struct{})
	writer := &blockingDownloadWriter{entered: entered, release: release, header: http.Header{}}
	done := make(chan struct{})
	go func() { f.h.ServeHTTP(writer, f.request("GET", "/api/admin/sites/"+f.id+"/download", "")); close(done) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("download never streamed")
	}
	if w := record(f.h, putRequest(t, f.id, true, "new", "Bearer "+testUploadToken)); w.Code != 200 {
		t.Fatalf("update while downloading=%d %s", w.Code, w.Body)
	}
	f.clock.Advance(time.Hour)
	if err := f.reap.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("download blocked update/reap")
	}
	zr, err := zip.NewReader(bytes.NewReader(writer.body.Bytes()), int64(writer.body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range zr.File {
		if file.Name == "index.html" {
			r, _ := file.Open()
			b, _ := io.ReadAll(r)
			r.Close()
			if string(b) != "old" {
				t.Fatalf("snapshot changed: %s", b)
			}
		}
	}
}

type blockingDownloadWriter struct {
	header           http.Header
	body             bytes.Buffer
	entered, release chan struct{}
	once             sync.Once
}

func (w *blockingDownloadWriter) Header() http.Header { return w.header }
func (w *blockingDownloadWriter) WriteHeader(int)     {}
func (w *blockingDownloadWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered); <-w.release })
	return w.body.Write(p)
}
