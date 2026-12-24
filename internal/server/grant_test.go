package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nyx-drop/internal/clock"
)

func TestUploadGrantRoutes(t *testing.T) {
	cfg := siteConfig(t)
	cfg.SessionSecret = "grant-test-secret"
	clk := clock.NewFake(time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC))
	h, db := siteServer(t, cfg, clk)
	get := func() (string, string) {
		t.Helper()
		res := record(h, httptest.NewRequest("GET", "http://"+testBaseDomain+"/api/upload-grant", nil))
		var v struct {
			Grant     string `json:"grant"`
			ExpiresAt string `json:"expires_at"`
		}
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &v) != nil || v.Grant == "" {
			t.Fatalf("grant = %d %s", res.Code, res.Body)
		}
		return v.Grant, v.ExpiresAt
	}
	post := func(credential string) *httptest.ResponseRecorder {
		t.Helper()
		body, ct := multipartBody(t, archive(t, zipEntry{"index.html", "ok", 0}), "file")
		return record(h, uploadRequest(body, ct, "Bearer "+credential))
	}
	grant, expiry := get()
	if expiry != clk.Now().Add(15*time.Minute).Format(time.RFC3339) {
		t.Fatalf("expiry = %s", expiry)
	}
	for name, credential := range map[string]string{"tampered": grant + "x", "invalid": "not-a-grant"} {
		t.Run(name, func(t *testing.T) {
			if r := post(credential); r.Code != 401 {
				t.Fatalf("status = %d %s", r.Code, r.Body)
			}
		})
	}
	putBody, ct := multipartBody(t, archive(t, zipEntry{"index.html", "replacement", 0}), "file")
	put := httptest.NewRequest("PUT", "http://"+testBaseDomain+"/api/sites/trusty-tahr-x7k2mq", putBody)
	put.Header.Set("Content-Type", ct)
	put.Header.Set("Authorization", "Bearer "+grant)
	if r := record(h, put); r.Code != 401 {
		t.Fatalf("grant PUT = %d %s", r.Code, r.Body)
	}
	created := post(grant)
	if created.Code != 201 {
		t.Fatalf("grant POST = %d %s", created.Code, created.Body)
	}
	var site createdSite
	if err := json.Unmarshal(created.Body.Bytes(), &site); err != nil {
		t.Fatal(err)
	}
	row, err := db.Get(context.Background(), site.ID)
	if err != nil || row.Source != "web" {
		t.Fatalf("source = %+v %v", row, err)
	}
	if r := post(grant); r.Code != 401 {
		t.Fatalf("reused = %d %s", r.Code, r.Body)
	}
	expired, _ := get()
	clk.Advance(15 * time.Minute)
	if r := post(expired); r.Code != 401 {
		t.Fatalf("expired = %d %s", r.Code, r.Body)
	}
	if r := post(cfg.UploadToken); r.Code != 201 {
		t.Fatalf("api = %d %s", r.Code, r.Body)
	} else {
		var api createdSite
		_ = json.Unmarshal(r.Body.Bytes(), &api)
		row, err := db.Get(context.Background(), api.ID)
		if err != nil || row.Source != "api" {
			t.Fatalf("api source = %+v %v", row, err)
		}
	}
	for _, method := range []string{"HEAD", "POST", "OPTIONS"} {
		r := record(h, httptest.NewRequest(method, "http://"+testBaseDomain+"/api/upload-grant", nil))
		if r.Code != 405 || r.Header().Get("Content-Type") != "application/json" || r.Header().Get("Allow") != "GET" {
			t.Fatalf("%s grant = %d headers=%v", method, r.Code, r.Header())
		}
		if method != "HEAD" && !strings.Contains(r.Body.String(), `"error":"method not allowed"`) {
			t.Fatalf("%s grant = %s", method, r.Body)
		}
	}
	if r := record(h, httptest.NewRequest("GET", "http://"+testBaseDomain+"/", nil)); r.Code != 200 || !strings.Contains(r.Body.String(), "Deploy a site") {
		t.Fatalf("page = %d %s", r.Code, r.Body)
	}
}

func TestGrantConsumedByOnlyOneConcurrentRequest(t *testing.T) {
	cfg := siteConfig(t)
	cfg.SessionSecret = "grant-test-secret"
	h, _ := siteServer(t, cfg, clock.NewFake(time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)))
	res := record(h, httptest.NewRequest("GET", "http://"+testBaseDomain+"/api/upload-grant", nil))
	var v struct {
		Grant string `json:"grant"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make(chan int, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, ct := multipartBody(t, archive(t, zipEntry{"index.html", "ok", 0}), "file")
			codes <- record(h, uploadRequest(body, ct, "Bearer "+v.Grant)).Code
		}()
	}
	wg.Wait()
	close(codes)
	success := 0
	for code := range codes {
		if code == 201 {
			success++
		} else if code != 401 {
			t.Errorf("status %d", code)
		}
	}
	if success != 1 {
		t.Fatalf("successful uploads = %d", success)
	}
}
