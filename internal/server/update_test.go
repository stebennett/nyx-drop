package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"nyx-drop/internal/clock"
	"nyx-drop/internal/store"
)

func putRequest(t *testing.T, id string, zip bool, content string, auth string) *http.Request {
	t.Helper()
	var body *bytes.Buffer
	var ct string
	if zip {
		body, ct = multipartBody(t, archive(t, zipEntry{"index.html", content, 0}), "file")
	} else {
		body = new(bytes.Buffer)
		m := multipart.NewWriter(body)
		f, err := m.CreateFormFile("files", "index.html")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err = m.Close(); err != nil {
			t.Fatal(err)
		}
		ct = m.FormDataContentType()
	}
	r := httptest.NewRequest(http.MethodPut, "http://"+testBaseDomain+"/api/sites/"+id, body)
	r.Header.Set("Content-Type", ct)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}
func setupPUT(t *testing.T) (*srv, *store.DB, *clock.Fake, string) {
	t.Helper()
	cfg := siteConfig(t)
	clk := clock.NewFake(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	h, db := siteServer(t, cfg, clk)
	body, ct := multipartBody(t, archive(t, zipEntry{"index.html", "old", 0}), "file")
	w := record(h, uploadRequest(body, ct, "Bearer "+testUploadToken))
	if w.Code != 201 {
		t.Fatalf("create=%d %s", w.Code, w.Body)
	}
	var created createdSite
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return h.(*srv), db, clk, created.ID
}
func siteGET(h http.Handler, id string) *httptest.ResponseRecorder {
	return record(h, httptest.NewRequest("GET", "http://"+id+"."+testBaseDomain+"/", nil))
}
func TestPUTSameSecondDoesNotReuseLastModified(t *testing.T) {
	h, _, _, id := setupPUT(t)
	oldModified := siteGET(h, id).Header().Get("Last-Modified")
	if oldModified == "" {
		t.Fatal("initial revision should supply Last-Modified")
	}
	for _, body := range []string{"new", "newer"} {
		if w := record(h, putRequest(t, id, true, body, "Bearer "+testUploadToken)); w.Code != 200 {
			t.Fatalf("PUT=%d %s", w.Code, w.Body)
		}
		r := httptest.NewRequest("GET", "http://"+id+"."+testBaseDomain+"/", nil)
		r.Header.Set("If-Modified-Since", oldModified)
		w := record(h, r)
		if w.Code != 200 || w.Body.String() != body || w.Header().Get("Last-Modified") != "" {
			t.Fatalf("same-second conditional GET=%d %q headers=%v", w.Code, w.Body, w.Header())
		}
	}
}

func TestPUTExpiredAndInvalidUploadsDoNotMutate(t *testing.T) {
	h, db, clk, id := setupPUT(t)
	old, _ := db.Get(context.Background(), id)
	w := record(h, putRequest(t, id, true, strings.Repeat("x", 65), "Bearer "+testUploadToken))
	if w.Code != 413 {
		t.Fatalf("invalid upload=%d %s", w.Code, w.Body)
	}
	row, _ := db.Get(context.Background(), id)
	if row != old {
		t.Fatalf("invalid upload changed row: %+v", row)
	}
	clk.Advance(time.Hour)
	if w := record(h, putRequest(t, id, true, "new", "Bearer "+testUploadToken)); w.Code != 404 {
		t.Fatalf("expired PUT=%d %s", w.Code, w.Body)
	}
	row, _ = db.Get(context.Background(), id)
	if row != old {
		t.Fatalf("expired upload changed row: %+v", row)
	}
}

func TestPUTZIPFilesTokenAndMetadata(t *testing.T) {
	h, db, clk, id := setupPUT(t)
	ctx := context.Background()
	old, err := db.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	oldResponse := siteGET(h, id)
	oldETag := oldResponse.Header().Get("ETag")
	oldModified := oldResponse.Header().Get("Last-Modified")
	if w := record(h, putRequest(t, id, true, "wrong", "Bearer bogus")); w.Code != 401 {
		t.Fatalf("auth=%d", w.Code)
	}
	if w := record(h, putRequest(t, "unknown-otter-abc123", true, "wrong", "Bearer "+testUploadToken)); w.Code != 404 {
		t.Fatalf("unknown=%d", w.Code)
	}
	clk.Advance(time.Minute)
	for _, tc := range []struct {
		zip  bool
		body string
	}{{true, "new"}, {false, "latest"}} {
		w := record(h, putRequest(t, id, tc.zip, tc.body, "Bearer "+testUploadToken))
		if w.Code != 200 {
			t.Fatalf("PUT=%d %s", w.Code, w.Body)
		}
		var got createdSite
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.ID != id || got.URL != h.deps.Config.SiteURL(id) || !got.ExpiresAt.Equal(clk.Now().Add(time.Hour)) {
			t.Fatalf("response=%+v", got)
		}
		row, err := db.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if row.ID != old.ID || !row.CreatedAt.Equal(old.CreatedAt) || row.Source != old.Source || !row.UpdatedAt.Equal(clk.Now()) || !row.ExpiresAt.Equal(clk.Now().Add(time.Hour)) || row.SizeBytes != int64(len(tc.body)) || row.FileCount != 1 || row.ContentGeneration == "" {
			t.Fatalf("row=%+v", row)
		}
		gotTree := siteGET(h, id)
		if gotTree.Code != 200 || gotTree.Body.String() != tc.body {
			t.Fatalf("GET=%d %q", gotTree.Code, gotTree.Body)
		}
		if gotTree.Header().Get("ETag") == oldETag {
			t.Fatal("updated content reused old ETag")
		}
		conditional := httptest.NewRequest("GET", "http://"+id+"."+testBaseDomain+"/", nil)
		conditional.Header.Set("If-Modified-Since", oldModified)
		if w := record(h, conditional); w.Code != 200 {
			t.Fatalf("old Last-Modified yielded %d", w.Code)
		}
		if w := siteGET(h, id); w.Code != 200 {
			t.Fatal(w.Code)
		}
		marker, err := os.ReadFile(filepath.Join(h.deps.Config.DataDir, "sites", id, ".nyx-generation"))
		if err != nil || string(marker) != row.ContentGeneration {
			t.Fatalf("marker=%q %v", marker, err)
		}
		if w := record(h, httptest.NewRequest("GET", "http://"+id+"."+testBaseDomain+"/.nyx-generation", nil)); w.Code != 404 {
			t.Fatal("marker exposed")
		}
		clk.Advance(time.Minute)
	}
	if err := db.SetPermanent(ctx, id, true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(2 * time.Hour)
	if w := record(h, putRequest(t, id, true, "permanent", "Bearer "+testUploadToken)); w.Code != 200 {
		t.Fatalf("permanent PUT=%d %s", w.Code, w.Body)
	}
	row, _ := db.Get(ctx, id)
	if !row.Permanent || !row.ExpiresAt.Equal(clk.Now().Add(time.Hour)) {
		t.Fatalf("permanence lost: %+v", row)
	}
	if _, err := db.GetUpdateIntent(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("intent=%v", err)
	}
	metricsResponse := record(h, httptest.NewRequest("GET", "http://"+testBaseDomain+"/metrics", nil))
	if !strings.Contains(metricsResponse.Body.String(), "sites_updated_total 3") {
		t.Fatalf("update counter missing: %s", metricsResponse.Body)
	}
}
func TestConcurrentPUTsSerializeAndServeOnlyCompleteRevision(t *testing.T) {
	h, db, clk, id := setupPUT(t)
	c := h.sites.updates
	original := c.Rename
	reached := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	c.Rename = func(src, dst string) error {
		if src == filepath.Join(h.deps.Config.DataDir, "sites", id) {
			once.Do(func() { close(reached); <-resume })
		}
		return original(src, dst)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	results := make([]*httptest.ResponseRecorder, 2)
	go func() {
		defer wg.Done()
		results[0] = record(h, putRequest(t, id, true, "one", "Bearer "+testUploadToken))
	}()
	<-reached
	go func() {
		defer wg.Done()
		results[1] = record(h, putRequest(t, id, false, "two", "Bearer "+testUploadToken))
	}()
	if w := siteGET(h, id); w.Code != 404 {
		t.Fatalf("swap gate GET=%d", w.Code)
	}
	close(resume)
	wg.Wait()
	for i, w := range results {
		if w.Code != 200 {
			t.Fatalf("PUT %d=%d %s", i, w.Code, w.Body)
		}
	}
	row, err := db.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.ContentGeneration == "" || row.FileCount != 1 || row.SizeBytes != 3 || !row.ExpiresAt.Equal(clk.Now().Add(time.Hour)) {
		t.Fatalf("metadata=%+v", row)
	}
	if w := siteGET(h, id); w.Code != 200 || w.Body.String() != "two" {
		t.Fatalf("final GET=%d %s", w.Code, w.Body)
	}
}

func TestPUTRollbackAndFenceDuringSwap(t *testing.T) {
	h, db, _, id := setupPUT(t)
	ctx := context.Background()
	before, _ := db.Get(ctx, id)
	c := h.sites.updates
	original := c.Rename
	reached := make(chan struct{})
	resume := make(chan struct{})
	c.Rename = func(src, dst string) error {
		if strings.HasSuffix(src, filepath.Join("sites", id)) {
			close(reached)
			<-resume
			return &os.LinkError{Op: "renameat2", Old: src, New: dst, Err: syscall.ENOSPC}
		}
		return original(src, dst)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	var response *httptest.ResponseRecorder
	go func() {
		defer wg.Done()
		response = record(h, putRequest(t, id, true, "new", "Bearer "+testUploadToken))
	}()
	<-reached
	if w := siteGET(h, id); w.Code != 404 {
		t.Fatalf("fenced GET=%d %s", w.Code, w.Body)
	}
	close(resume)
	wg.Wait()
	if response.Code != 500 {
		t.Fatalf("rollback PUT=%d %s", response.Code, response.Body)
	}
	after, _ := db.Get(ctx, id)
	if after != before {
		t.Fatalf("rollback row changed: before=%+v after=%+v", before, after)
	}
	if w := siteGET(h, id); w.Code != 200 || w.Body.String() != "old" {
		t.Fatalf("rollback GET=%d %s", w.Code, w.Body)
	}
	if _, err := db.GetUpdateIntent(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("intent=%v", err)
	}
}
