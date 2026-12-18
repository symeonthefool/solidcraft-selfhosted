package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupTestServer(t *testing.T, maxBackups int) (*Server, string, string) {
	t.Helper()
	siteDir := t.TempDir()
	dataDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(siteDir, "upstream-version.txt"), []byte("0.67.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<!doctype html><html><body>SolidCraft</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "sw.js"), []byte("// sw"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "build.json"), []byte(`{"version":"0.67.1-deadbeef","files":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "manifest.webmanifest"), []byte(`{"name":"SolidCraft"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "solidcraft-web-8778d46dc25e055e.js"), []byte("console.log('ok');"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Large hashed wasm asset (>1024 bytes) to test no-store cache header and gzip.
	bigWasm := bytes.Repeat([]byte("wasm"), 512)
	if err := os.WriteFile(filepath.Join(siteDir, "solidcraft-web-8778d46dc25e055e_bg.wasm"), bigWasm, 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{
		ListenAddr:   ":0",
		SiteDir:      siteDir,
		DataDir:      dataDir,
		MaxBackups:   maxBackups,
		MaxFileBytes: 16 << 20,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, siteDir, dataDir
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestFileCRUDIdempotencyBackupsAndConflicts(t *testing.T) {
	srv, _, dataDir := setupTestServer(t, 3)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := ts.Client()
	designName := "Arm Bracket (2).sc"
	encoded := url.PathEscape(designName)

	// 1. Initial PUT
	v1 := []byte("design-v1")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+encoded, bytes.NewReader(v1))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT v1 status = %d", resp.StatusCode)
	}
	var put1 PutFileResponse
	_ = json.NewDecoder(resp.Body).Decode(&put1)
	resp.Body.Close()
	if put1.Sha256 != shaHex(v1) || put1.Unchanged || put1.ConflictCopy != "" {
		t.Fatalf("unexpected put1 response: %+v", put1)
	}

	// 2. Identical PUT should report unchanged and NOT create a backup
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+encoded, bytes.NewReader(v1))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var putSame PutFileResponse
	_ = json.NewDecoder(resp.Body).Decode(&putSame)
	resp.Body.Close()
	if !putSame.Unchanged {
		t.Fatalf("expected unchanged=true on identical upload, got %+v", putSame)
	}
	if entries, _ := os.ReadDir(filepath.Join(dataDir, "backups", designName)); len(entries) != 0 {
		t.Fatalf("expected 0 backups after unchanged upload, got %d", len(entries))
	}

	// 3. GET + ETag / 304 check
	resp, err = client.Get(ts.URL + "/api/files/" + encoded)
	if err != nil {
		t.Fatal(err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(gotBody, v1) {
		t.Fatalf("GET returned %q, want %q", gotBody, v1)
	}
	etag := resp.Header.Get("ETag")
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/files/"+encoded, nil)
	req.Header.Set("If-None-Match", etag)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", resp.StatusCode)
	}

	// 4. Overwrite 4 times with matching X-Base-SHA256 -> rolling pruning keeps maxBackups=3
	prevSha := put1.Sha256
	for i := 2; i <= 5; i++ {
		payload := []byte(fmt.Sprintf("design-v%d", i))
		req, _ = http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+encoded, bytes.NewReader(payload))
		req.Header.Set("X-Base-SHA256", prevSha)
		resp, err = client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var pr PutFileResponse
		_ = json.NewDecoder(resp.Body).Decode(&pr)
		resp.Body.Close()
		if pr.ConflictCopy != "" {
			t.Fatalf("unexpected conflict copy on sequential save %d: %s", i, pr.ConflictCopy)
		}
		prevSha = pr.Sha256
	}

	backupEntries, err := os.ReadDir(filepath.Join(dataDir, "backups", designName))
	if err != nil {
		t.Fatal(err)
	}
	if len(backupEntries) != 3 {
		t.Fatalf("expected 3 rolling backups, got %d", len(backupEntries))
	}

	// 5. Stale X-Base-SHA256 creates conflict copy in /data/designs and preserves backup
	vConflict := []byte("design-stale-tab")
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+encoded, bytes.NewReader(vConflict))
	req.Header.Set("X-Base-SHA256", put1.Sha256) // stale!
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var putConflict PutFileResponse
	_ = json.NewDecoder(resp.Body).Decode(&putConflict)
	resp.Body.Close()
	if putConflict.ConflictCopy == "" || !strings.Contains(putConflict.ConflictCopy, "Arm Bracket (2) (conflict ") {
		t.Fatalf("expected conflictCopy filename, got %+v", putConflict)
	}
	conflictBytes, err := os.ReadFile(filepath.Join(dataDir, "designs", putConflict.ConflictCopy))
	if err != nil {
		t.Fatalf("reading conflict copy: %v", err)
	}
	if string(conflictBytes) != "design-v5" {
		t.Fatalf("conflict copy = %q, want design-v5", conflictBytes)
	}

	// 6. List backups via API and download a backup snapshot
	resp, err = client.Get(ts.URL + "/api/backups/" + encoded)
	if err != nil {
		t.Fatal(err)
	}
	var backupList struct {
		Backups []BackupEntry `json:"backups"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&backupList)
	resp.Body.Close()
	if len(backupList.Backups) != 3 {
		t.Fatalf("GET /api/backups/%s returned %d items, want 3", encoded, len(backupList.Backups))
	}

	dlResp, err := client.Get(ts.URL + "/api/backups/" + encoded + "/" + url.PathEscape(backupList.Backups[0].BackupFile))
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || len(dlBytes) == 0 {
		t.Fatalf("downloading backup failed: status=%d len=%d", dlResp.StatusCode, len(dlBytes))
	}

	// 7. Delete design moves current file into backups and removes from designs
	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/api/files/"+encoded, nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "designs", designName)); !os.IsNotExist(err) {
		t.Fatalf("design should have been deleted from /data/designs")
	}
	resp, err = client.Get(ts.URL + "/api/backups/" + encoded)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&backupList)
	resp.Body.Close()
	hasDeletedSnap := false
	for _, b := range backupList.Backups {
		if strings.Contains(b.BackupFile, "_deleted_") {
			hasDeletedSnap = true
		}
	}
	if !hasDeletedSnap {
		t.Fatalf("expected _deleted_ snapshot in backups: %+v", backupList.Backups)
	}
}

func TestRejectsTraversalAndReservedNames(t *testing.T) {
	srv, _, _ := setupTestServer(t, 5)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	badPaths := []string{
		"/api/files/../secret.sc",
		"/api/files/..%2Fsecret.sc",
		"/api/files/sub%2Fpart.sc",
		"/api/files/.hidden.sc",
		"/api/files/recovery.sc",
		"/api/files/recovery.solidcraft",
		"/api/files/recovery.json",
		"/api/files/keep-123-0.sc",
		"/api/files/foo.crswap",
		"/api/files/foo.tmp",
		"/api/files/foo.base.sc",
	}
	for _, p := range badPaths {
		for _, method := range []string{http.MethodPut, http.MethodGet, http.MethodDelete} {
			req, _ := http.NewRequest(method, ts.URL+p, strings.NewReader("bad"))
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("%s %s error: %v", method, p, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s %s status = %d, want 400", method, p, resp.StatusCode)
			}
		}
	}
}

func TestPrefsRevisioningAndStaticHeaders(t *testing.T) {
	srv, _, _ := setupTestServer(t, 5)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := ts.Client()

	// Empty initial prefs
	resp, err := client.Get(ts.URL + "/api/prefs")
	if err != nil {
		t.Fatal(err)
	}
	var p0 PrefsState
	_ = json.NewDecoder(resp.Body).Decode(&p0)
	resp.Body.Close()
	if p0.Revision != 0 || len(p0.Items) != 0 {
		t.Fatalf("unexpected initial prefs: %+v", p0)
	}

	// Update prefs (unknown keys ignored, allowed keys persisted)
	body := `{"items":{"solidcraft.loading-tone":"light","solidcraft.prefs":"{\"units\":\"mm\"}","ignored.key":"nope"}}`
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/prefs", strings.NewReader(body))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var p1 PrefsState
	_ = json.NewDecoder(resp.Body).Decode(&p1)
	resp.Body.Close()
	if p1.Revision != 1 || p1.Items["solidcraft.loading-tone"] != "light" || p1.Items["ignored.key"] != "" {
		t.Fatalf("unexpected p1: %+v", p1)
	}

	// Identical PUT keeps revision=1
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/api/prefs", strings.NewReader(body))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var p2 PrefsState
	_ = json.NewDecoder(resp.Body).Decode(&p2)
	resp.Body.Close()
	if p2.Revision != 1 {
		t.Fatalf("expected revision to stay 1 on unchanged prefs, got %d", p2.Revision)
	}

	// Check /api/state includes version, files, prefs
	resp, err = client.Get(ts.URL + "/api/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var hz map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&hz)
	resp.Body.Close()
	if hz["ok"] != true || hz["solidcraftVersion"] != "0.67.1" {
		t.Fatalf("unexpected healthz: %+v", hz)
	}

	// Check static cache headers & gzip for immutable wasm vs no-cache index/manifest
	resp, err = client.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("/ Cache-Control = %q, want no-cache", cc)
	}

	resp, err = client.Get(ts.URL + "/solidcraft-web-8778d46dc25e055e.js")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("hashed js Cache-Control = %q, want immutable", cc)
	}

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/solidcraft-web-8778d46dc25e055e_bg.wasm", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	// Disable auto-decompression to check Content-Encoding header
	rawClient := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err = rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("wasm Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/wasm") {
		t.Fatalf("wasm Content-Type = %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding on wasm")
	}
	gr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	uncompressed, err := io.ReadAll(gr)
	gr.Close()
	resp.Body.Close()
	if err != nil || len(uncompressed) != 2048 {
		t.Fatalf("gzipped wasm body mismatch: len=%d err=%v", len(uncompressed), err)
	}
}
