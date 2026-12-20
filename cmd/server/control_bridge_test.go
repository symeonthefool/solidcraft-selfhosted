package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func postBridgeJSON(t *testing.T, urlStr string, body any, withHeader bool) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if withHeader {
		req.Header.Set("X-SolidCraft-Sync", "1")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestControlBridgeSecurityAndPathValidation(t *testing.T) {
	designsDir := t.TempDir()
	var savedRel string
	var savedBytes []byte
	cb, err := NewControlBridge(designsDir, "", func(relPath string, data []byte) (string, error) {
		savedRel = relPath
		savedBytes = append([]byte(nil), data...)
		return "sha-fake", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()

	// 1. Missing X-SolidCraft-Sync header must return 403.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/control/poll", cb.HandlePoll)
	mux.HandleFunc("/api/control/reply", cb.HandleReply)
	mux.HandleFunc("/api/control/disconnect", cb.HandleDisconnect)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	resp := postBridgeJSON(t, ts.URL+"/api/control/poll", map[string]any{"clientId": "tab-1"}, false)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("poll without header status = %d, want 403", resp.StatusCode)
	}

	resp = postBridgeJSON(t, ts.URL+"/api/control/reply", map[string]any{"clientId": "tab-1", "reqId": "r-1"}, false)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("reply without header status = %d, want 403", resp.StatusCode)
	}

	resp = postBridgeJSON(t, ts.URL+"/api/control/disconnect", map[string]any{"clientId": "tab-1"}, false)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disconnect without header status = %d, want 403", resp.StatusCode)
	}

	// 2. allow_paths / design_folders stripped at top-level and inside batch steps.
	cmd, _, err := cb.prepareBrowserCommand("engine.batch", map[string]any{
		"allow_paths":    []any{designsDir},
		"design_folders": []any{designsDir},
		"commands": []any{
			map[string]any{
				"command": "solid.box",
				"params": map[string]any{
					"length":      10,
					"allow_paths": []any{designsDir},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("prepareBrowserCommand batch: %v", err)
	}
	if _, ok := cmd.Params["allow_paths"]; ok {
		t.Fatalf("allow_paths leaked in top-level params: %v", cmd.Params)
	}
	if _, ok := cmd.Params["design_folders"]; ok {
		t.Fatalf("design_folders leaked in top-level params: %v", cmd.Params)
	}
	step0 := cmd.Params["commands"].([]any)[0].(map[string]any)["params"].(map[string]any)
	if _, ok := step0["allow_paths"]; ok {
		t.Fatalf("allow_paths leaked in batch step params: %v", step0)
	}

	// 3. Traversal and out-of-scope paths must be rejected.
	badCases := []struct {
		method string
		params map[string]any
	}{
		{"ui.screenshot", map[string]any{"path": "../outside.png"}},
		{"ui.screenshot", map[string]any{"path": "/etc/passwd"}},
		{"ui.render", map[string]any{"path": filepath.Join(filepath.Dir(cb.ScratchDir()), "escape.png")}},
		{"engine.execute", map[string]any{"command": "doc.open", "params": map[string]any{"path": "/etc/passwd"}}},
		{"engine.execute", map[string]any{"command": "doc.open", "params": map[string]any{"path": "../secret.sc"}}},
		{"engine.execute", map[string]any{"command": "file.save_as", "params": map[string]any{"path": "../escape.sc"}}},
		{"engine.execute", map[string]any{"command": "file.save_as", "params": map[string]any{"path": "/tmp/escape.sc"}}},
	}
	for _, tc := range badCases {
		if _, _, err := cb.prepareBrowserCommand(tc.method, tc.params); err == nil {
			t.Fatalf("expected error for %s %v, got nil", tc.method, tc.params)
		}
	}

	// 4. Valid scratch screenshot rewrite and persistence.
	shotPath := filepath.Join(cb.ScratchDir(), "shot-1.png")
	shotCmd, shotTarget, err := cb.prepareBrowserCommand("ui.screenshot", map[string]any{"path": shotPath})
	if err != nil {
		t.Fatalf("valid scratch screenshot rejected: %v", err)
	}
	if !strings.HasPrefix(shotCmd.CaptureDownloadName, "__mcp_bridge_") {
		t.Fatalf("unexpected CaptureDownloadName: %q", shotCmd.CaptureDownloadName)
	}
	if gotPath, _ := shotCmd.Params["path"].(string); gotPath != "/downloads/"+shotCmd.CaptureDownloadName {
		t.Fatalf("rewritten screenshot path = %q", gotPath)
	}
	wantPNG := []byte("\x89PNG\r\n\x1a\nfake")
	if err := cb.persistCapturedFile(shotTarget, base64.StdEncoding.EncodeToString(wantPNG)); err != nil {
		t.Fatalf("persistCapturedFile scratch: %v", err)
	}
	gotPNG, err := os.ReadFile(shotPath)
	if err != nil || !bytes.Equal(gotPNG, wantPNG) {
		t.Fatalf("scratch file mismatch: err=%v data=%q", err, gotPNG)
	}

	// 5. Subfolder file.save_as rewrite and persistence via saveDesignFn.
	saveCmd, saveTarget, err := cb.prepareBrowserCommand("engine.execute", map[string]any{
		"command": "file.save_as",
		"params":  map[string]any{"path": "Brackets/Mount.sc"},
	})
	if err != nil {
		t.Fatalf("valid subfolder save rejected: %v", err)
	}
	if saveCmd.SaveSubfolderRelPath != "Brackets/Mount.sc" {
		t.Fatalf("SaveSubfolderRelPath = %q, want Brackets/Mount.sc", saveCmd.SaveSubfolderRelPath)
	}
	wantSC := []byte("design-bytes")
	if err := cb.persistCapturedFile(saveTarget, base64.StdEncoding.EncodeToString(wantSC)); err != nil {
		t.Fatalf("persistCapturedFile subfolder: %v", err)
	}
	if savedRel != "Brackets/Mount.sc" || !bytes.Equal(savedBytes, wantSC) {
		t.Fatalf("saveDesignFn got (%q, %q), want (Brackets/Mount.sc, %q)", savedRel, savedBytes, wantSC)
	}

	// 6. Root file.save_as rewrites to /opfs/<name> and sets AwaitWrites.
	rootCmd, rootTarget, err := cb.prepareBrowserCommand("engine.execute", map[string]any{
		"command": "file.save_as",
		"params":  map[string]any{"path": "Part.sc"},
	})
	if err != nil {
		t.Fatalf("valid root save rejected: %v", err)
	}
	if rootTarget != nil || rootCmd.SaveOpfsName != "Part.sc" || !rootCmd.AwaitWrites {
		t.Fatalf("unexpected root save rewrite: cmd=%+v target=%+v", rootCmd, rootTarget)
	}
	if p := rootCmd.Params["params"].(map[string]any)["path"]; p != "/opfs/Part.sc" {
		t.Fatalf("root save path = %v, want /opfs/Part.sc", p)
	}

	// 7. Existing doc.open validates file existence.
	existing := filepath.Join(designsDir, "Brackets", "OpenMe.sc")
	if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	openCmd, _, err := cb.prepareBrowserCommand("engine.execute", map[string]any{
		"command": "doc.open",
		"params":  map[string]any{"path": filepath.Join(designsDir, "Brackets", "OpenMe.sc")},
	})
	if err != nil {
		t.Fatalf("valid doc.open rejected: %v", err)
	}
	if openCmd.OpenRelPath != "Brackets/OpenMe.sc" {
		t.Fatalf("OpenRelPath = %q, want Brackets/OpenMe.sc", openCmd.OpenRelPath)
	}
}

func TestControlBridgeTCPProtocolAndTabPriority(t *testing.T) {
	cb, err := NewControlBridge(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()

	// 1. Quiet EOF probe (like Remote::try_connect).
	probe, err := net.DialTimeout("tcp", cb.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = probe.Close()

	// 2. Wrong token rejected.
	badConn, err := net.DialTimeout("tcp", cb.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer badConn.Close()
	_, _ = badConn.Write([]byte(`{"id":1,"method":"control.capabilities","params":{},"token":"wrong"}` + "\n"))
	badLine, err := bufio.NewReader(badConn).ReadString('\n')
	if err != nil || !strings.Contains(badLine, `"unauthorized"`) {
		t.Fatalf("expected unauthorized reply, got err=%v line=%q", err, badLine)
	}

	// 3. Authenticated control.capabilities & control.running.
	conn, err := net.DialTimeout("tcp", cb.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)

	send := func(msg map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(msg)
		if _, err := conn.Write(append(raw, '\n')); err != nil {
			t.Fatal(err)
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(line), &out); err != nil {
			t.Fatalf("bad JSON %q: %v", line, err)
		}
		return out
	}

	capReply := send(map[string]any{"id": 1, "method": "control.capabilities", "params": map[string]any{}, "token": cb.Token()})
	if capReply["ok"] != true {
		t.Fatalf("capabilities reply = %v", capReply)
	}
	runReply := send(map[string]any{"id": 2, "method": "control.running", "params": map[string]any{}})
	if runReply["ok"] != true {
		t.Fatalf("running reply = %v", runReply)
	}

	// 4. Register two tabs (tab-hidden and tab-focused), verify routing prefers focused and fails over on disconnect.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/control/poll", cb.HandlePoll)
	mux.HandleFunc("/api/control/reply", cb.HandleReply)
	mux.HandleFunc("/api/control/disconnect", cb.HandleDisconnect)
	ts := httptest.NewServer(mux)

	var wg sync.WaitGroup
	var handledBy sync.Map
	stopHidden := make(chan struct{})
	stopFocused := make(chan struct{})
	var closeHiddenOnce sync.Once
	var closeFocusedOnce sync.Once
	closeHidden := func() { closeHiddenOnce.Do(func() { close(stopHidden) }) }
	closeFocused := func() { closeFocusedOnce.Do(func() { close(stopFocused) }) }

	t.Cleanup(func() {
		closeFocused()
		closeHidden()
		cb.Close()
		ts.CloseClientConnections()
		wg.Wait()
		ts.Close()
	})

	startTab := func(clientID string, visible, focused bool, lastInteraction int64, stopCh <-chan struct{}) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-stopCh
			cancel()
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				rawPoll, _ := json.Marshal(map[string]any{
					"clientId":          clientID,
					"visible":           visible,
					"focused":           focused,
					"lastInteractionMs": lastInteraction,
				})
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/control/poll", bytes.NewReader(rawPoll))
				if err != nil {
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-SolidCraft-Sync", "1")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				var data struct {
					Command *bridgeCommand `json:"command"`
				}
				_ = json.NewDecoder(resp.Body).Decode(&data)
				resp.Body.Close()
				if data.Command == nil {
					continue
				}
				handledBy.Store(data.Command.Method, clientID)
				var result any = map[string]any{"client": clientID}
				if data.Command.Method == "control.subscribe" {
					result = map[string]any{"document_id": "doc-1", "revision": 1}
				}
				rawRep, _ := json.Marshal(map[string]any{
					"clientId":   clientID,
					"reqId":      data.Command.ReqID,
					"ok":         true,
					"result":     result,
					"documentId": "doc-1",
					"revision":   1,
				})
				repReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/control/reply", bytes.NewReader(rawRep))
				if err != nil {
					return
				}
				repReq.Header.Set("Content-Type", "application/json")
				repReq.Header.Set("X-SolidCraft-Sync", "1")
				rep, err := http.DefaultClient.Do(repReq)
				if err != nil {
					return
				}
				rep.Body.Close()
			}
		}()
	}

	startTab("tab-hidden", false, false, 100, stopHidden)
	startTab("tab-focused", true, true, 50, stopFocused)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && cb.LiveClientCount() < 2 {
		time.Sleep(15 * time.Millisecond)
	}
	if cb.LiveClientCount() != 2 {
		t.Fatalf("LiveClientCount = %d, want 2", cb.LiveClientCount())
	}

	subReply := send(map[string]any{"id": 3, "method": "control.subscribe", "params": map[string]any{}})
	if subReply["ok"] != true {
		t.Fatalf("subscribe reply = %v", subReply)
	}
	if who, _ := handledBy.Load("control.subscribe"); who != "tab-focused" {
		t.Fatalf("expected tab-focused to handle subscribe, got %v", who)
	}

	// Verify design.changed event push over TCP subscription.
	cb.notifyDesignState("doc-1", 2)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	evLine, err := reader.ReadString('\n')
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil || !strings.Contains(evLine, `"design.changed"`) || !strings.Contains(evLine, `"revision":2`) {
		t.Fatalf("expected design.changed rev 2, got err=%v line=%q", err, evLine)
	}

	// Verify an active long-poll wakes immediately on HandleDisconnect.
	wakeStart := time.Now()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		resp := postBridgeJSON(t, ts.URL+"/api/control/poll", map[string]any{
			"clientId": "tab-focused",
			"visible":  true,
			"focused":  true,
		}, true)
		resp.Body.Close()
	}()
	time.Sleep(25 * time.Millisecond)

	// Disconnect tab-focused; active poll must wake promptly, late poll must not re-register,
	// and next command must route to tab-hidden.
	closeFocused()
	disc := postBridgeJSON(t, ts.URL+"/api/control/disconnect", map[string]any{"clientId": "tab-focused"}, true)
	disc.Body.Close()

	select {
	case <-pollDone:
		if elapsed := time.Since(wakeStart); elapsed > 2*time.Second {
			t.Fatalf("active long-poll took too long to wake on disconnect: %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active long-poll did not wake immediately on HandleDisconnect")
	}

	latePollStart := time.Now()
	lateResp := postBridgeJSON(t, ts.URL+"/api/control/poll", map[string]any{
		"clientId":          "tab-focused",
		"visible":           true,
		"focused":           true,
		"lastInteractionMs": 99999,
	}, true)
	lateResp.Body.Close()
	if elapsed := time.Since(latePollStart); elapsed > 2*time.Second {
		t.Fatalf("late poll from disconnected client blocked for %v", elapsed)
	}
	if got := cb.LiveClientCount(); got != 1 {
		t.Fatalf("LiveClientCount after disconnect + late poll = %d, want 1", got)
	}

	revReply := send(map[string]any{"id": 4, "method": "document.revision", "params": map[string]any{}})
	if revReply["ok"] != true {
		t.Fatalf("document.revision failover reply = %v", revReply)
	}
	if who, _ := handledBy.Load("document.revision"); who != "tab-hidden" {
		t.Fatalf("expected tab-hidden after failover, got %v", who)
	}
}

func TestMCPSessionRouterTransitionsAndRetry(t *testing.T) {
	makeMockBackend := func(name string, staleFirst *atomic.Bool) *httptest.Server {
		var seq atomic.Int64
		var mu sync.Mutex
		sessions := map[string]bool{}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer test-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			sid := r.Header.Get("Mcp-Session-Id")
			if r.Method == http.MethodDelete {
				mu.Lock()
				delete(sessions, sid)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			body, _ := io.ReadAll(r.Body)
			if isInitializeJSON(body) {
				newID := name + "-" + strings.Repeat("a", 4) + "-" + string(rune('0'+seq.Add(1)))
				mu.Lock()
				sessions[newID] = true
				mu.Unlock()
				w.Header().Set("Mcp-Session-Id", newID)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"backend":"` + name + `"}}`))
				return
			}
			mu.Lock()
			ok := sessions[sid]
			mu.Unlock()
			if !ok {
				http.Error(w, "session not found", http.StatusNotFound)
				return
			}
			if isInitializedNotification(body) {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if staleFirst != nil && staleFirst.CompareAndSwap(true, false) {
				mu.Lock()
				delete(sessions, sid)
				mu.Unlock()
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"backend":"` + name + `","realSession":"` + sid + `"}}`))
		}))
	}

	var staleLive atomic.Bool
	headlessSrv := makeMockBackend("headless", nil)
	defer headlessSrv.Close()
	liveSrv := makeMockBackend("live", &staleLive)
	defer liveSrv.Close()

	hURL, _ := url.Parse(headlessSrv.URL)
	lURL, _ := url.Parse(liveSrv.URL)

	rt := newMCPSessionRouter("test-token", &http.Transport{})

	call := func(method, sid string, body string, backendKey string, target *url.URL) *http.Response {
		req := httptest.NewRequest(method, "http://example.local/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		rw := httptest.NewRecorder()
		rt.serveHTTP(rw, req, target, backendKey, hURL, lURL)
		return rw.Result()
	}

	// 1. Initialize while headless -> virtual session ID returned.
	initResp := call(http.MethodPost, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, "headless", hURL)
	vid := initResp.Header.Get("Mcp-Session-Id")
	if initResp.StatusCode != http.StatusOK || !strings.HasPrefix(vid, "scv1-") {
		t.Fatalf("unexpected init resp: status=%d sid=%q", initResp.StatusCode, vid)
	}

	// 2. First call on live backend lazily initializes live session.
	liveResp := call(http.MethodPost, vid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}`, "live", lURL)
	liveBody, _ := io.ReadAll(liveResp.Body)
	if liveResp.StatusCode != http.StatusOK || !strings.Contains(string(liveBody), `"backend":"live"`) {
		t.Fatalf("expected live backend response after lazy init, got status=%d body=%s", liveResp.StatusCode, liveBody)
	}
	if liveResp.Header.Get("Mcp-Session-Id") != vid {
		t.Fatalf("virtual session id changed: %q != %q", liveResp.Header.Get("Mcp-Session-Id"), vid)
	}

	// Next live call hits staleFirst=true -> backend returns 404 once -> router re-initializes and succeeds.
	staleLive.Store(true)
	liveRetry := call(http.MethodPost, vid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}`, "live", lURL)
	retryBody, _ := io.ReadAll(liveRetry.Body)
	if liveRetry.StatusCode != http.StatusOK || !strings.Contains(string(retryBody), `"backend":"live"`) {
		t.Fatalf("expected seamless 404 re-init retry on live backend, got status=%d body=%s", liveRetry.StatusCode, retryBody)
	}

	// 3. Switch back to headless with the same virtual session ID.
	hResp := call(http.MethodPost, vid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}`, "headless", hURL)
	hBody, _ := io.ReadAll(hResp.Body)
	if hResp.StatusCode != http.StatusOK || !strings.Contains(string(hBody), `"backend":"headless"`) {
		t.Fatalf("expected headless backend response, got status=%d body=%s", hResp.StatusCode, hBody)
	}

	// 4. DELETE removes virtual session; subsequent call returns 404.
	delResp := call(http.MethodDelete, vid, "", "headless", hURL)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delResp.StatusCode)
	}
	afterDel := call(http.MethodPost, vid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}`, "headless", hURL)
	if afterDel.StatusCode != http.StatusNotFound {
		t.Fatalf("post-DELETE status = %d, want 404", afterDel.StatusCode)
	}
}

func TestControlBridgeServerSideUIRender(t *testing.T) {
	tmp := t.TempDir()
	designsDir := filepath.Join(tmp, "designs")
	if err := os.MkdirAll(designsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(tmp, "args.log")
	docCopy := filepath.Join(tmp, "doc.json")
	camCopy := filepath.Join(tmp, "cam.json")
	mockCLI := filepath.Join(tmp, "mock-solidcraft-cli")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$@" > "` + argsLog + `"
in_file=""
out_file=""
cam_json=""
while [ $# -gt 0 ]; do
  case "$1" in
    --in) in_file="$2"; shift 2 ;;
    --out) out_file="$2"; shift 2 ;;
    --camera) cam_json="$2"; shift 2 ;;
    *) shift ;;
  esac
done
cp "$in_file" "` + docCopy + `"
printf '%s' "$cam_json" > "` + camCopy + `"
printf '\211PNG\r\n\032\nmock-render' > "$out_file"
printf '{"bytes":19,"height":480,"width":640,"renderer":"gpu-software","labels":"bodies","labelled":[{"body":"Body1","label":"Body1","pixel":[320,240]}],"unlabelled":[],"hidden":[],"path":"%s"}\n' "$out_file"
`
	if err := os.WriteFile(mockCLI, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cb, err := NewControlBridge(designsDir, mockCLI, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/control/poll", cb.HandlePoll)
	mux.HandleFunc("/api/control/reply", cb.HandleReply)
	ts := httptest.NewServer(mux)

	stopTab := make(chan struct{})
	var closeTabOnce sync.Once
	closeTab := func() { closeTabOnce.Do(func() { close(stopTab) }) }
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stopTab
		cancel()
	}()
	var wg sync.WaitGroup
	t.Cleanup(func() {
		closeTab()
		cb.Close()
		ts.CloseClientConnections()
		wg.Wait()
		ts.Close()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			rawPoll, _ := json.Marshal(map[string]any{
				"clientId":          "tab-render",
				"visible":           false,
				"focused":           false,
				"lastInteractionMs": 10,
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/control/poll", bytes.NewReader(rawPoll))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-SolidCraft-Sync", "1")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			var data struct {
				Command *bridgeCommand `json:"command"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&data)
			resp.Body.Close()
			if data.Command == nil {
				continue
			}

			var result any
			switch data.Command.Method {
			case "document.export":
				result = map[string]any{
					"document_id": "doc-r",
					"revision":    3,
					"text":        `{"format":"solidcraft/96","name":"Live","units":"mm","features":[]}`,
				}
			case "ui.camera":
				result = map[string]any{
					"target":   []float64{5, 10, 15},
					"yaw":      0.75,
					"pitch":    0.5,
					"roll":     0.1,
					"distance": 120.0,
					"fov":      nil,
					"up":       "Z",
					"frame":    nil,
				}
			default:
				result = map[string]any{}
			}
			rawRep, _ := json.Marshal(map[string]any{
				"clientId": "tab-render",
				"reqId":    data.Command.ReqID,
				"ok":       true,
				"result":   result,
			})
			repReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/control/reply", bytes.NewReader(rawRep))
			if err != nil {
				return
			}
			repReq.Header.Set("Content-Type", "application/json")
			repReq.Header.Set("X-SolidCraft-Sync", "1")
			rep, err := http.DefaultClient.Do(repReq)
			if err != nil {
				return
			}
			rep.Body.Close()
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && cb.LiveClientCount() < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	if cb.LiveClientCount() != 1 {
		t.Fatalf("LiveClientCount = %d, want 1", cb.LiveClientCount())
	}

	conn, err := net.DialTimeout("tcp", cb.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	shotPath := filepath.Join(cb.ScratchDir(), "model-shot.png")
	reqRaw, _ := json.Marshal(map[string]any{
		"id":     9,
		"method": "ui.render",
		"params": map[string]any{
			"path":        shotPath,
			"width":       640,
			"height":      480,
			"grid":        false,
			"axes":        false,
			"supersample": 1,
			"labels":      "bodies",
		},
		"token": cb.Token(),
	})
	if _, err := conn.Write(append(reqRaw, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}

	var reply struct {
		OK     bool           `json:"ok"`
		Error  string         `json:"error"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &reply); err != nil {
		t.Fatalf("bad JSON reply %q: %v", line, err)
	}
	if !reply.OK {
		t.Fatalf("ui.render reply failed: %s", reply.Error)
	}
	if reply.Result["path"] != shotPath || reply.Result["labels"] != "bodies" {
		t.Fatalf("unexpected ui.render result: %v", reply.Result)
	}
	if int(reply.Result["bytes"].(float64)) != len("\x89PNG\r\n\x1a\nmock-render") {
		t.Fatalf("unexpected byte count: %v", reply.Result["bytes"])
	}
	if _, ok := reply.Result["labelled"].([]any); !ok {
		t.Fatalf("missing labelled array in reply: %v", reply.Result)
	}

	pngData, err := os.ReadFile(shotPath)
	if err != nil || string(pngData) != "\x89PNG\r\n\x1a\nmock-render" {
		t.Fatalf("scratch PNG mismatch: err=%v data=%q", err, pngData)
	}

	docBytes, err := os.ReadFile(docCopy)
	if err != nil || !strings.Contains(string(docBytes), `"name":"Live"`) {
		t.Fatalf("exported design mismatch: err=%v data=%q", err, docBytes)
	}

	camBytes, err := os.ReadFile(camCopy)
	if err != nil {
		t.Fatalf("missing camera JSON: %v", err)
	}
	var camMap map[string]any
	if err := json.Unmarshal(camBytes, &camMap); err != nil {
		t.Fatalf("invalid camera JSON %q: %v", camBytes, err)
	}
	for _, forbidden := range []string{"up", "roll", "frame"} {
		if _, exists := camMap[forbidden]; exists {
			t.Fatalf("forbidden key %q leaked into snapshot camera: %v", forbidden, camMap)
		}
	}
	if camMap["fov"] != float64(0) {
		t.Fatalf("expected null fov mapped to 0, got %v", camMap["fov"])
	}

	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("missing args log: %v", err)
	}
	argsStr := string(argsBytes)
	for _, want := range []string{"snapshot", "--width\n640", "--height\n480", "--no-grid", "--no-axes", "--supersample\n1", "--labels\nbodies"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("expected CLI arg %q in %q", want, argsStr)
		}
	}

	// Verify out-of-scope path traversal is still rejected by handleUIRender.
	badRaw, _ := json.Marshal(map[string]any{
		"id":     10,
		"method": "ui.render",
		"params": map[string]any{"path": "/etc/passwd"},
	})
	if _, err := conn.Write(append(badRaw, '\n')); err != nil {
		t.Fatal(err)
	}
	badLine, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.Contains(badLine, `"ok":false`) {
		t.Fatalf("expected path rejection for /etc/passwd, got err=%v line=%q", err, badLine)
	}
}
