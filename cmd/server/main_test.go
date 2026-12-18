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
	"unicode/utf8"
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
	srv, _, dataDir := setupTestServer(t, 5)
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
		"/api/files/foo.bak",
		"/api/files/Part.sc.bak",
		"/api/files/Part.SC.BAK",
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

	// Verify /api/state excludes .bak files and symlinks while still returning valid regular files.
	if err := os.WriteFile(filepath.Join(dataDir, "designs", "RealPart.sc"), []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "designs", "RealPart.sc.bak"), []byte("backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(dataDir, "designs", "SymlinkPart.sc")); err != nil {
		t.Fatal(err)
	}

	resp, err := ts.Client().Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Files []FileEntry `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state status = %d, want 200", resp.StatusCode)
	}
	if len(st.Files) != 1 || st.Files[0].Name != "RealPart.sc" {
		t.Fatalf("expected only RealPart.sc in /api/state, got %+v", st.Files)
	}

	// GET on a symlink inside designs/ must return 404.
	symResp, err := ts.Client().Get(ts.URL + "/api/files/SymlinkPart.sc")
	if err != nil {
		t.Fatal(err)
	}
	symResp.Body.Close()
	if symResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET symlink status = %d, want 404", symResp.StatusCode)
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

	// Check static cache headers & ETag 304 on / and immutable JS
	resp, err = client.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("/ Cache-Control = %q, want no-cache", cc)
	}
	indexETag := resp.Header.Get("ETag")
	if indexETag == "" {
		t.Fatalf("expected non-empty ETag on /")
	}
	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
	req304.Header.Set("If-None-Match", indexETag)
	resp304, err := client.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match / status = %d, want 304", resp304.StatusCode)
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
	if resp.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("wasm Vary = %q, want Accept-Encoding", resp.Header.Get("Vary"))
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

	// Accept-Encoding: gzip;q=0 must NOT compress, but should preserve Vary: Accept-Encoding.
	reqQ0, _ := http.NewRequest(http.MethodGet, ts.URL+"/solidcraft-web-8778d46dc25e055e_bg.wasm", nil)
	reqQ0.Header.Set("Accept-Encoding", "gzip;q=0")
	respQ0, err := rawClient.Do(reqQ0)
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(respQ0.Body)
	respQ0.Body.Close()
	if respQ0.Header.Get("Content-Encoding") != "" {
		t.Fatalf("gzip;q=0 unexpectedly compressed response: Content-Encoding=%q", respQ0.Header.Get("Content-Encoding"))
	}
	if respQ0.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("uncompressed wasm Vary = %q, want Accept-Encoding", respQ0.Header.Get("Vary"))
	}
	if len(rawBody) != 2048 {
		t.Fatalf("uncompressed wasm len = %d, want 2048", len(rawBody))
	}
}

func makeMinimalSite(t *testing.T) string {
	t.Helper()
	siteDir := t.TempDir()
	for name, content := range map[string]string{
		"upstream-version.txt": "0.67.1\n",
		"index.html":           "<!doctype html><html><body>SolidCraft</body></html>",
		"sw.js":                "// sw",
		"build.json":           `{"version":"0.67.1-deadbeef","files":[]}`,
	} {
		if err := os.WriteFile(filepath.Join(siteDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return siteDir
}

func TestMCPTokenGenerationPersistenceAndValidation(t *testing.T) {
	siteDir := makeMinimalSite(t)
	dataDir := t.TempDir()

	// Mock backend URL avoids needing the real solidcraft-cli binary in Go unit tests.
	mockBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer mockBackend.Close()

	// Invalid explicit tokens must fail fast.
	for _, bad := range []string{"short", "has space 0123456789"} {
		_, err := NewServer(Config{
			SiteDir:       siteDir,
			DataDir:       dataDir,
			MaxBackups:    5,
			MaxFileBytes:  16 << 20,
			MCPEnabled:    true,
			MCPToken:      bad,
			MCPBackendURL: mockBackend.URL,
		})
		if err == nil {
			t.Fatalf("expected error for invalid MCPToken %q", bad)
		}
	}

	// Auto-generated token should be created with 0600 permissions and reused across restarts.
	srv1, err := NewServer(Config{
		SiteDir:       siteDir,
		DataDir:       dataDir,
		MaxBackups:    5,
		MaxFileBytes:  16 << 20,
		MCPEnabled:    true,
		MCPBackendURL: mockBackend.URL,
	})
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	defer srv1.Close()

	tokenPath := filepath.Join(dataDir, "mcp.token")
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat %s: %v", tokenPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mcp.token permissions = %o, want 0600", perm)
	}
	if len(srv1.mcpToken) != 64 {
		t.Fatalf("generated token length = %d, want 64 hex chars", len(srv1.mcpToken))
	}

	srv2, err := NewServer(Config{
		SiteDir:       siteDir,
		DataDir:       dataDir,
		MaxBackups:    5,
		MaxFileBytes:  16 << 20,
		MCPEnabled:    true,
		MCPBackendURL: mockBackend.URL,
	})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	defer srv2.Close()

	if srv2.mcpToken != srv1.mcpToken {
		t.Fatalf("token not persisted across restarts: %q != %q", srv2.mcpToken, srv1.mcpToken)
	}
}

func TestMCPAuthAndReverseProxy(t *testing.T) {
	siteDir := makeMinimalSite(t)
	dataDir := t.TempDir()
	const expectedToken = "test-mcp-token-0123456789abcdef"

	type observedReq struct {
		Method    string
		Path      string
		Host      string
		Origin    string
		Auth      string
		SessionID string
		Body      string
	}
	var lastReq observedReq

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		lastReq = observedReq{
			Method:    r.Method,
			Path:      r.URL.Path,
			Host:      r.Host,
			Origin:    r.Header.Get("Origin"),
			Auth:      r.Header.Get("Authorization"),
			SessionID: r.Header.Get("Mcp-Session-Id"),
			Body:      string(bodyBytes),
		}
		if r.URL.Path != "/mcp" {
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		if r.Header.Get("Origin") != "" {
			http.Error(w, "non-loopback origin leaked", http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			http.Error(w, "unauthorized upstream", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-abc-123")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	defer mockUpstream.Close()

	srv, err := NewServer(Config{
		SiteDir:       siteDir,
		DataDir:       dataDir,
		MaxBackups:    5,
		MaxFileBytes:  16 << 20,
		MCPEnabled:    true,
		MCPToken:      expectedToken,
		MCPBackendURL: mockUpstream.URL,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()
	client := ts.Client()

	// 1. /api/healthz shows mcp enabled & ready without exposing token
	resp, err := client.Get(ts.URL + "/api/healthz")
	if err != nil {
		t.Fatal(err)
	}
	hzRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(hzRaw), expectedToken) {
		t.Fatalf("/api/healthz leaked MCP token: %s", string(hzRaw))
	}
	var hz struct {
		OK  bool            `json:"ok"`
		MCP MCPHealthStatus `json:"mcp"`
	}
	if err := json.Unmarshal(hzRaw, &hz); err != nil {
		t.Fatal(err)
	}
	if !hz.OK || !hz.MCP.Enabled || !hz.MCP.Ready {
		t.Fatalf("unexpected healthz mcp block: %+v", hz)
	}

	// 2. Unauthenticated or wrong-token requests fail with 401; multi-segment returns 404
	for _, tc := range []struct {
		path   string
		auth   string
		status int
	}{
		{"/mcp", "", http.StatusUnauthorized},
		{"/mcp", "Bearer wrong-token-0123456789", http.StatusUnauthorized},
		{"/mcp/wrong-token-0123456789", "", http.StatusUnauthorized},
		{"/mcp/" + expectedToken, "Bearer wrong-token-0123456789", http.StatusUnauthorized},
		{"/mcp/" + expectedToken + "/extra", "", http.StatusNotFound},
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+tc.path, strings.NewReader(`{}`))
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("POST %s (auth=%q) status = %d, want %d", tc.path, tc.auth, resp.StatusCode, tc.status)
		}
	}

	upstreamURL, _ := url.Parse(mockUpstream.URL)

	// 3. Valid Bearer auth on /mcp strips remote Origin, sets loopback Host, preserves Mcp-Session-Id
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"method":"initialize"}`))
	req.Header.Set("Authorization", "Bearer "+expectedToken)
	req.Header.Set("Origin", "https://cad.example.com")
	req.Header.Set("Mcp-Session-Id", "sess-initial")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("Mcp-Session-Id") != "sess-abc-123" {
		t.Fatalf("missing proxied Mcp-Session-Id header: %v", resp.Header)
	}
	if lastReq.Host != upstreamURL.Host || lastReq.Origin != "" || lastReq.Path != "/mcp" {
		t.Fatalf("unexpected proxied request metadata: %+v (want host=%s)", lastReq, upstreamURL.Host)
	}

	// 4. Valid URL-token auth on /mcp/<token> works for both POST and DELETE without client Authorization header
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/mcp/"+expectedToken, strings.NewReader(`{"method":"tools/call"}`))
	req.Header.Set("Mcp-Session-Id", "sess-abc-123")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || lastReq.SessionID != "sess-abc-123" {
		t.Fatalf("POST /mcp/<token> failed: status=%d lastReq=%+v", resp.StatusCode, lastReq)
	}

	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/mcp/"+expectedToken, nil)
	req.Header.Set("Mcp-Session-Id", "sess-abc-123")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || lastReq.Method != http.MethodDelete {
		t.Fatalf("DELETE /mcp/<token> failed: status=%d lastReq=%+v", resp.StatusCode, lastReq)
	}
}

func TestLongFilenameBackupAndConflictCopy(t *testing.T) {
	srv, _, dataDir := setupTestServer(t, 3)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := ts.Client()
	names := []string{
		strings.Repeat("a", 252) + ".sc", // 255 ASCII bytes
		strings.Repeat("日", 84) + ".sc",  // 255 multi-byte UTF-8 bytes
		"a." + strings.Repeat("x", 253),  // 255 bytes with oversized "extension"
	}

	for _, name := range names {
		if len(name) != 255 {
			t.Fatalf("test bug: expected 255-byte name, got %d", len(name))
		}
		enc := url.PathEscape(name)

		// 1. Initial PUT
		v1 := []byte("long-v1-" + name[:8])
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+enc, bytes.NewReader(v1))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("PUT v1 %q: %v", name, err)
		}
		var p1 PutFileResponse
		_ = json.NewDecoder(resp.Body).Decode(&p1)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT v1 status = %d", resp.StatusCode)
		}

		// 2. Sequential overwrite creates backup without spinning or failing
		v2 := []byte("long-v2-" + name[:8])
		req, _ = http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+enc, bytes.NewReader(v2))
		req.Header.Set("X-Base-SHA256", p1.Sha256)
		resp, err = client.Do(req)
		if err != nil {
			t.Fatalf("PUT v2 %q: %v", name, err)
		}
		var p2 PutFileResponse
		_ = json.NewDecoder(resp.Body).Decode(&p2)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || p2.ConflictCopy != "" {
			t.Fatalf("unexpected PUT v2 result: status=%d resp=%+v", resp.StatusCode, p2)
		}

		// 3. Stale X-Base-SHA256 creates bounded <=255 UTF-8-valid conflict copy
		v3 := []byte("long-v3-" + name[:8])
		req, _ = http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+enc, bytes.NewReader(v3))
		req.Header.Set("X-Base-SHA256", p1.Sha256) // stale
		resp, err = client.Do(req)
		if err != nil {
			t.Fatalf("PUT v3 %q: %v", name, err)
		}
		var p3 PutFileResponse
		_ = json.NewDecoder(resp.Body).Decode(&p3)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT v3 conflict status = %d", resp.StatusCode)
		}
		if p3.ConflictCopy == "" || len(p3.ConflictCopy) > 255 || !utf8.ValidString(p3.ConflictCopy) {
			t.Fatalf("invalid conflictCopy for %q: len=%d valid=%v name=%q", name, len(p3.ConflictCopy), utf8.ValidString(p3.ConflictCopy), p3.ConflictCopy)
		}
		gotConflict, err := os.ReadFile(filepath.Join(dataDir, "designs", p3.ConflictCopy))
		if err != nil || !bytes.Equal(gotConflict, v2) {
			t.Fatalf("conflict copy mismatch: err=%v body=%q want=%q", err, gotConflict, v2)
		}

		// 4. DELETE creates _deleted_ backup
		req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/api/files/"+enc, nil)
		resp, err = client.Do(req)
		if err != nil {
			t.Fatalf("DELETE %q: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("DELETE %q status = %d", name, resp.StatusCode)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "designs", name)); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be deleted", name)
		}
	}
}

func TestRenameFileEndpoint(t *testing.T) {
	srv, _, dataDir := setupTestServer(t, 5)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := ts.Client()
	putFile := func(name string, data []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/files/"+url.PathEscape(name), bytes.NewReader(data))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s status = %d", name, resp.StatusCode)
		}
	}
	doRename := func(from, to string, overwrite bool) (*http.Response, []byte) {
		t.Helper()
		payload, _ := json.Marshal(RenameFileRequest{From: from, To: to, Overwrite: overwrite})
		resp, err := client.Post(ts.URL+"/api/rename", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, body
	}

	origBytes := []byte("design-original-bytes")
	putFile("Old.sc", origBytes)
	putFile("Existing.sc", []byte("existing-bytes"))

	// 1. Successful rename Old.sc -> New.sc
	resp, body := doRename("Old.sc", "New.sc", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename Old.sc -> New.sc status=%d body=%s", resp.StatusCode, body)
	}
	var rn RenameFileResponse
	if err := json.Unmarshal(body, &rn); err != nil {
		t.Fatal(err)
	}
	if rn.From != "Old.sc" || rn.To != "New.sc" || rn.Sha256 != shaHex(origBytes) || rn.Size != int64(len(origBytes)) {
		t.Fatalf("unexpected rename response: %+v", rn)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "designs", "Old.sc")); !os.IsNotExist(err) {
		t.Fatalf("Old.sc should have been removed after rename")
	}
	gotNew, err := os.ReadFile(filepath.Join(dataDir, "designs", "New.sc"))
	if err != nil || !bytes.Equal(gotNew, origBytes) {
		t.Fatalf("New.sc mismatch: err=%v body=%q", err, gotNew)
	}
	// Verify _renamed_ backup was created under backups/Old.sc/
	oldBackups, err := os.ReadDir(filepath.Join(dataDir, "backups", "Old.sc"))
	if err != nil || len(oldBackups) != 1 || !strings.Contains(oldBackups[0].Name(), "_renamed_") {
		t.Fatalf("expected _renamed_ backup under backups/Old.sc, got err=%v entries=%v", err, oldBackups)
	}

	// 2. Collision with existing file and overwrite=false returns 409 Conflict
	resp, _ = doRename("New.sc", "Existing.sc", false)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on collision, got %d", resp.StatusCode)
	}

	// 3. Collision with overwrite=true succeeds and backs up overwritten target
	resp, _ = doRename("New.sc", "Existing.sc", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on overwrite=true, got %d", resp.StatusCode)
	}
	gotOverwritten, _ := os.ReadFile(filepath.Join(dataDir, "designs", "Existing.sc"))
	if !bytes.Equal(gotOverwritten, origBytes) {
		t.Fatalf("Existing.sc after overwrite = %q, want %q", gotOverwritten, origBytes)
	}
	targetBackups, err := os.ReadDir(filepath.Join(dataDir, "backups", "Existing.sc"))
	if err != nil || len(targetBackups) != 1 || !strings.Contains(targetBackups[0].Name(), "_save_") {
		t.Fatalf("expected _save_ backup of overwritten Existing.sc, got err=%v entries=%v", err, targetBackups)
	}

	// 4. Missing source returns 404 Not Found
	resp, _ = doRename("DoesNotExist.sc", "Elsewhere.sc", false)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing source, got %d", resp.StatusCode)
	}

	// 5. Invalid/reserved names return 400 Bad Request
	for _, tc := range [][2]string{
		{"../Existing.sc", "Good.sc"},
		{"Existing.sc", "../Evil.sc"},
		{"Existing.sc", "Part.sc.bak"},
		{"Existing.sc", "recovery.sc"},
	} {
		resp, _ = doRename(tc[0], tc[1], false)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d", tc, resp.StatusCode)
		}
	}
}
