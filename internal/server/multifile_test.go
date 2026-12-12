package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nyx-drop/internal/clock"
)

type uploadPart struct{ field, name, content string }

func filesBody(t *testing.T, parts ...uploadPart) (*bytes.Buffer, string) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, p := range parts {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="`+p.field+`"; filename="`+p.name+`"`)
		h.Set("Content-Type", "application/octet-stream")
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, p.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &b, mw.FormDataContentType()
}

func TestMultipartFilesPublishNestedPathsAndPromoteOnce(t *testing.T) {
	cfg := siteConfig(t)
	h, db := siteServer(t, cfg, clock.NewFake(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)))
	body, ct := filesBody(t,
		uploadPart{"files", "bundle/inner/index.html", "nested"},
		uploadPart{"files", "bundle/assets/app.css", "body{}"},
		uploadPart{"files", "bundle/.git/config", strings.Repeat("x", 100)},
		uploadPart{"files", "bundle/.env", "secret"},
	)
	res := record(h, uploadRequest(body, ct, "Bearer "+testUploadToken))
	if res.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", res.Code, res.Body)
	}
	var created createdSite
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	row, err := db.Get(context.Background(), created.ID)
	if err != nil || row.FileCount != 2 || row.SizeBytes != 12 {
		t.Fatalf("row = %+v %v", row, err)
	}
	for _, tc := range []struct {
		path, want string
		status     int
	}{
		{"/inner/index.html", "nested", 200}, {"/assets/app.css", "body{}", 200},
		{"/", "", 404}, {"/bundle/inner/index.html", "", 404},
		{"/.git/config", "", 404}, {"/.env", "", 404},
	} {
		res := record(h, httptest.NewRequest("GET", created.URL+tc.path, nil))
		if res.Code != tc.status || (tc.status == 200 && res.Body.String() != tc.want) {
			t.Errorf("GET %s = %d %q, want %d %q", tc.path, res.Code, res.Body, tc.status, tc.want)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "sites", created.ID, "bundle")); !os.IsNotExist(err) {
		t.Fatalf("root directory not promoted: %v", err)
	}
	assertEmptyDirs(t, cfg.DataDir, "tmp")
}

func TestMultipartFilesAtRootAndFailures(t *testing.T) {
	cfg := siteConfig(t)
	h, db := siteServer(t, cfg, clock.NewFake(time.Time{}))
	goodZip := archive(t, zipEntry{"index.html", "zip", 0})
	for _, tc := range []struct {
		name   string
		parts  []uploadPart
		status int
	}{
		{"neither", nil, 400},
		{"both", []uploadPart{{"file", "site.zip", string(goodZip)}, {"files", "index.html", "x"}}, 400},
		{"zip after files", []uploadPart{{"files", "index.html", "x"}, {"file", "site.zip", string(goodZip)}}, 400},
		{"unknown field", []uploadPart{{"files", "index.html", "x"}, {"other", "x", "y"}}, 400},
		{"empty filename", []uploadPart{{"files", "", "x"}}, 400},
		{"dot only", []uploadPart{{"files", ".git/config", "hidden"}, {"files", ".env", "hidden"}}, 400},
		{"duplicate", []uploadPart{{"files", "x", "a"}, {"files", "x", "b"}}, 400},
		{"duplicate filtered", []uploadPart{{"files", ".env", "a"}, {"files", ".env", "b"}}, 400},
		{"ancestor conflict", []uploadPart{{"files", "x/y", "a"}, {"files", "x", "b"}}, 400},
		{"descendant conflict", []uploadPart{{"files", "x", "a"}, {"files", "x/y", "b"}}, 400},
		{"traversal", []uploadPart{{"files", "x/../y", "a"}}, 400},
		{"absolute", []uploadPart{{"files", "/x", "a"}}, 400},
		{"backslash", []uploadPart{{"files", `x\\y`, "a"}}, 400},
		{"control", []uploadPart{{"files", "x\x7fy", "a"}}, 400},
		{"non utf8", []uploadPart{{"files", "x\xffy", "a"}}, 400},
		{"drive", []uploadPart{{"files", "C:/x", "a"}}, 400},
		{"overlong", []uploadPart{{"files", strings.Repeat("a/", 2048) + "x", "a"}}, 400},
		{"count", []uploadPart{{"files", "a", "a"}, {"files", "b", "b"}, {"files", "c", "c"}, {"files", "d", "d"}}, 413},
		{"site size", []uploadPart{{"files", "index.html", strings.Repeat("z", 65)}}, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, ct := filesBody(t, tc.parts...)
			assertJSONError(t, record(h, uploadRequest(body, ct, "Bearer "+testUploadToken)), tc.status)
			assertEmptyDirs(t, cfg.DataDir, "tmp", "sites")
			n, _, err := db.Counts(context.Background())
			if err != nil || n != 0 {
				t.Fatalf("invalid request persisted %d rows: %v", n, err)
			}
		})
	}
	body, ct := filesBody(t, uploadPart{"files", "index.html", "home"}, uploadPart{"files", "docs/index.html", "docs"})
	res := record(h, uploadRequest(body, ct, "Bearer "+testUploadToken))
	if res.Code != 201 {
		t.Fatalf("at-root create = %d %s", res.Code, res.Body)
	}
	var created createdSite
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, content string }{{"/", "home"}, {"/docs/", "docs"}} {
		got := record(h, httptest.NewRequest("GET", created.URL+tc.path, nil))
		if got.Code != 200 || got.Body.String() != tc.content {
			t.Errorf("GET %s: %d %q", tc.path, got.Code, got.Body)
		}
	}
}

func TestMultipartFilesRejectsRequestBudgetIncludingEpilogue(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		cfg := siteConfig(t)
		h, _ := siteServer(t, cfg, clock.NewFake(time.Time{}))
		body, ct := filesBody(t, uploadPart{"files", "index.html", "ok"})
		body.Write(bytes.Repeat([]byte("e"), int(cfg.MaxUploadSize)))
		r := uploadRequest(body, ct, "Bearer "+testUploadToken)
		if chunked {
			r.ContentLength = -1
		}
		assertJSONError(t, record(h, r), 413)
		assertEmptyDirs(t, cfg.DataDir, "tmp", "sites")
	}
}
