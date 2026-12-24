package server

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdminDownloadExcludesGenerationAndCleansFailedSnapshot(t *testing.T) {
	f := newAdminActionsFixture(t)
	if w := record(f.h, putRequest(t, f.id, true, "updated", "Bearer "+testUploadToken)); w.Code != 200 {
		t.Fatalf("PUT=%d %s", w.Code, w.Body)
	}
	w := f.action(http.MethodGet, "/download", "")
	if w.Code != 200 {
		t.Fatalf("download=%d %s", w.Code, w.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != "index.html" {
		t.Fatalf("unexpected ZIP entries: %+v", zr.File)
	}
	r, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(b) != "updated" {
		t.Fatalf("snapshot=%q %v", b, err)
	}
	// A corrupt site tree must not leak a partial ZIP or leave tmp debris.
	if err := os.Symlink("index.html", filepath.Join(f.dataDir, "sites", f.id, "unsafe-link")); err != nil {
		t.Fatal(err)
	}
	w = f.action(http.MethodGet, "/download", "")
	if w.Code != 500 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("corrupt download=%d %s", w.Code, w.Body)
	}
	entries, err := os.ReadDir(filepath.Join(f.dataDir, "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("partial ZIP remains: %v %v", entries, err)
	}
}

func TestAdminActionsSessionOriginAndMethods(t *testing.T) {
	f := newAdminActionsFixture(t)
	for _, route := range []struct{ method, suffix string }{
		{http.MethodPost, "/permanent"}, {http.MethodDelete, "/permanent"},
		{http.MethodDelete, ""}, {http.MethodGet, "/download"},
	} {
		path := "/api/admin/sites/" + f.id + route.suffix
		if w := record(f.h, httptest.NewRequest(route.method, f.origin+path, nil)); w.Code != 401 {
			t.Fatalf("anonymous %s %s=%d", route.method, path, w.Code)
		}
	}
	if w := f.action(http.MethodPost, "/download", f.origin); w.Code != 405 {
		t.Fatalf("unsupported download method=%d", w.Code)
	}
	if w := f.action(http.MethodGet, "/permanent", ""); w.Code != 405 {
		t.Fatalf("unsupported permanence method=%d", w.Code)
	}
	if w := f.action(http.MethodPost, "/permanent", "https://sibling."+testBaseDomain); w.Code != 403 {
		t.Fatalf("sibling origin=%d", w.Code)
	}
	if w := f.action(http.MethodDelete, "/permanent", "https://sibling."+testBaseDomain); w.Code != 403 {
		t.Fatalf("sibling origin=%d", w.Code)
	}
	for _, suffix := range []string{"/download", "/permanent", ""} {
		method := http.MethodDelete
		if suffix == "/download" {
			method = http.MethodGet
		}
		w := record(f.h, f.request(method, "/api/admin/sites/bad%2Fid"+suffix, f.origin))
		if w.Code != 404 {
			t.Fatalf("invalid id %s=%d", suffix, w.Code)
		}
	}
}

func TestAdminActionsEmbeddedControls(t *testing.T) {
	f := newAdminActionsFixture(t)
	page := record(f.h, f.request("GET", "/admin", ""))
	if page.Code != 200 || !strings.Contains(page.Body.String(), "<th>Actions</th>") || !strings.Contains(page.Body.String(), "colspan=\"8\"") {
		t.Fatalf("admin table=%d %s", page.Code, page.Body)
	}
	js := record(f.h, httptest.NewRequest("GET", f.origin+"/static/admin.js", nil))
	for _, part := range []string{"actionsCell(site)", "window.confirm(", "/permanent", "/download", "credentials: \"same-origin\""} {
		if !strings.Contains(js.Body.String(), part) {
			t.Errorf("UI missing %s", part)
		}
	}
}
