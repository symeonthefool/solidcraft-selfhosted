package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	syncBridgeHeader      = "X-SolidCraft-Sync"
	maxControlConnections = 32
	maxControlLineBytes   = 64 << 20
	maxControlReplyBytes  = 64 << 20
	maxControlReqBody     = 16 << 20
	controlPollWait       = 20 * time.Second
	controlStaleAfter     = 6 * time.Second
	controlDisconnectTTL  = 15 * time.Second
	maxVirtualSessions    = 256
)

type bridgeCommand struct {
	ReqID                string         `json:"reqId"`
	Method               string         `json:"method"`
	Params               map[string]any `json:"params"`
	CaptureDownloadName  string         `json:"captureDownloadName,omitempty"`
	OpenRelPath          string         `json:"openRelPath,omitempty"`
	OpenCommand          string         `json:"openCommand,omitempty"`
	SaveOpfsName         string         `json:"saveOpfsName,omitempty"`
	SaveSubfolderRelPath string         `json:"saveSubfolderRelPath,omitempty"`
	AwaitWrites          bool           `json:"awaitWrites,omitempty"`
}

type browserPollRequest struct {
	ClientID          string `json:"clientId"`
	Visible           bool   `json:"visible"`
	Focused           bool   `json:"focused"`
	LastInteractionMs int64  `json:"lastInteractionMs"`
	DocumentID        string `json:"documentId"`
	Revision          int64  `json:"revision"`
}

type browserReplyRequest struct {
	ClientID       string          `json:"clientId"`
	ReqID          string          `json:"reqId"`
	OK             bool            `json:"ok"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          string          `json:"error,omitempty"`
	CapturedBase64 string          `json:"capturedBase64,omitempty"`
	DocumentID     string          `json:"documentId,omitempty"`
	Revision       int64           `json:"revision,omitempty"`
}

type browserDisconnectRequest struct {
	ClientID string `json:"clientId"`
}

type captureTarget struct {
	absPath   string
	relDesign string
	inScratch bool
}

type bridgeReply struct {
	ok             bool
	result         json.RawMessage
	errMsg         string
	capturedBase64 string
}

type pendingBridgeReq struct {
	reqID    string
	clientID string
	method   string
	replyCh  chan bridgeReply
	cancel   context.CancelFunc
	started  time.Time
}

type browserClient struct {
	id                string
	visible           bool
	focused           bool
	lastInteractionMs int64
	lastSeen          time.Time
	pollWaiters       int
	cmdCh             chan *bridgeCommand
	stopCh            chan struct{}
	stopped           bool
	documentID        string
	revision          int64
}

func (c *browserClient) closeStopLocked() {
	if !c.stopped {
		c.stopped = true
		close(c.stopCh)
	}
}

type tcpSubscriber struct {
	mu       sync.Mutex
	conn     net.Conn
	lastDoc  string
	lastRev  int64
	hasState bool
	closed   bool
}

func (sub *tcpSubscriber) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed {
		return net.ErrClosed
	}
	_ = sub.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = sub.conn.Write(b)
	_ = sub.conn.SetWriteDeadline(time.Time{})
	return err
}

func (sub *tcpSubscriber) close() {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return
	}
	sub.closed = true
	conn := sub.conn
	sub.mu.Unlock()
	_ = conn.Close()
}

type ControlBridge struct {
	ln           net.Listener
	addr         string
	token        string
	designsDir   string
	cliBin       string
	scratchRoot  string
	saveDesignFn func(relPath string, data []byte) (string, error)

	mu               sync.Mutex
	clients          map[string]*browserClient
	disconnected     map[string]time.Time
	lastUsedClientID string
	pending          map[string]*pendingBridgeReq
	subscribers      map[*tcpSubscriber]struct{}
	openTCPConns     int
	tcpConns         map[net.Conn]struct{}
	closed           bool

	reqSeq    atomic.Uint64
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func NewControlBridge(designsDir, cliBin string, saveDesignFn func(relPath string, data []byte) (string, error)) (*ControlBridge, error) {
	var tokBuf [32]byte
	if _, err := rand.Read(tokBuf[:]); err != nil {
		return nil, fmt.Errorf("generating control bridge token: %w", err)
	}
	scratchRoot, err := os.MkdirTemp("", "solidcraft-mcp-scratch-*")
	if err != nil {
		return nil, fmt.Errorf("creating MCP scratch dir: %w", err)
	}
	if err := os.Chmod(scratchRoot, 0o700); err != nil {
		_ = os.RemoveAll(scratchRoot)
		return nil, fmt.Errorf("chmod MCP scratch dir: %w", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(scratchRoot)
		return nil, fmt.Errorf("listening on loopback control port: %w", err)
	}

	b := &ControlBridge{
		ln:           ln,
		addr:         ln.Addr().String(),
		token:        hex.EncodeToString(tokBuf[:]),
		designsDir:   designsDir,
		cliBin:       cliBin,
		scratchRoot:  scratchRoot,
		saveDesignFn: saveDesignFn,
		clients:      make(map[string]*browserClient),
		disconnected: make(map[string]time.Time),
		pending:      make(map[string]*pendingBridgeReq),
		subscribers:  make(map[*tcpSubscriber]struct{}),
		tcpConns:     make(map[net.Conn]struct{}),
		stopCh:       make(chan struct{}),
	}
	b.wg.Add(1)
	go b.acceptLoop()
	return b, nil
}

func (b *ControlBridge) Addr() string       { return b.addr }
func (b *ControlBridge) Token() string      { return b.token }
func (b *ControlBridge) ScratchDir() string { return b.scratchRoot }

func (b *ControlBridge) Close() {
	b.closeOnce.Do(func() {
		close(b.stopCh)
		_ = b.ln.Close()

		b.mu.Lock()
		b.closed = true
		for _, p := range b.pending {
			p.cancel()
		}
		for sub := range b.subscribers {
			delete(b.subscribers, sub)
			go sub.close()
		}
		for conn := range b.tcpConns {
			_ = conn.Close()
		}
		b.mu.Unlock()
	})
	b.wg.Wait()
	_ = os.RemoveAll(b.scratchRoot)
}

func (b *ControlBridge) pruneStaleClientsLocked(now time.Time) bool {
	removed := false
	for id, c := range b.clients {
		if c.pollWaiters == 0 && now.Sub(c.lastSeen) > controlStaleAfter {
			c.closeStopLocked()
			delete(b.clients, id)
			if b.lastUsedClientID == id {
				b.lastUsedClientID = ""
			}
			b.cancelClientPendingLocked(id, "browser tab disconnected")
			removed = true
		}
	}
	for id, ts := range b.disconnected {
		if now.Sub(ts) > controlDisconnectTTL {
			delete(b.disconnected, id)
		}
	}
	return removed
}

func (b *ControlBridge) cancelClientPendingLocked(clientID, reason string) {
	for reqID, p := range b.pending {
		if p.clientID == clientID {
			delete(b.pending, reqID)
			select {
			case p.replyCh <- bridgeReply{ok: false, errMsg: reason}:
			default:
			}
			p.cancel()
		}
	}
}

func (b *ControlBridge) LiveClientCount() int {
	b.mu.Lock()
	b.pruneStaleClientsLocked(time.Now())
	n := len(b.clients)
	b.mu.Unlock()
	if n == 0 {
		b.closeAllSubscribers()
	}
	return n
}

func (b *ControlBridge) closeAllSubscribers() {
	b.mu.Lock()
	var subs []*tcpSubscriber
	for sub := range b.subscribers {
		subs = append(subs, sub)
		delete(b.subscribers, sub)
	}
	b.mu.Unlock()
	for _, sub := range subs {
		sub.close()
	}
}

func (b *ControlBridge) notifyDesignState(docID string, rev int64) {
	if docID == "" {
		return
	}
	b.mu.Lock()
	var targets []*tcpSubscriber
	for sub := range b.subscribers {
		if !sub.hasState || sub.lastDoc != docID || rev > sub.lastRev {
			sub.lastDoc = docID
			sub.lastRev = rev
			sub.hasState = true
			targets = append(targets, sub)
		}
	}
	b.mu.Unlock()

	if len(targets) == 0 {
		return
	}
	ev := map[string]any{
		"event": "design.changed",
		"params": map[string]any{
			"document_id": docID,
			"revision":    rev,
		},
	}
	for _, sub := range targets {
		if err := sub.sendJSON(ev); err != nil {
			b.mu.Lock()
			delete(b.subscribers, sub)
			b.mu.Unlock()
			sub.close()
		}
	}
}

func isValidClientID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func requireSyncHeader(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(syncBridgeHeader) != "1" {
		http.Error(w, "missing required "+syncBridgeHeader+" header", http.StatusForbidden)
		return false
	}
	return true
}

func (b *ControlBridge) HandlePoll(w http.ResponseWriter, r *http.Request) {
	if !requireSyncHeader(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req browserPollRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if !isValidClientID(req.ClientID) {
		http.Error(w, "invalid clientId", http.StatusBadRequest)
		return
	}

	now := time.Now()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"command": nil})
		return
	}
	b.pruneStaleClientsLocked(now)
	if discAt, ok := b.disconnected[req.ClientID]; ok && now.Sub(discAt) <= controlDisconnectTTL {
		b.mu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"command": nil})
		return
	}
	c, ok := b.clients[req.ClientID]
	if !ok {
		c = &browserClient{
			id:     req.ClientID,
			cmdCh:  make(chan *bridgeCommand, 16),
			stopCh: make(chan struct{}),
		}
		b.clients[req.ClientID] = c
	}
	c.visible = req.Visible
	c.focused = req.Focused
	c.lastInteractionMs = req.LastInteractionMs
	c.lastSeen = now
	c.pollWaiters++
	stateChanged := false
	if req.DocumentID != "" && (c.documentID != req.DocumentID || c.revision != req.Revision) {
		c.documentID = req.DocumentID
		c.revision = req.Revision
		stateChanged = true
	}
	cmdCh := c.cmdCh
	clientStopCh := c.stopCh
	b.mu.Unlock()

	if stateChanged {
		b.notifyDesignState(req.DocumentID, req.Revision)
	}

	defer func() {
		b.mu.Lock()
		if cur, exists := b.clients[req.ClientID]; exists && cur == c {
			cur.pollWaiters--
			cur.lastSeen = time.Now()
		}
		b.mu.Unlock()
	}()

	timer := time.NewTimer(controlPollWait)
	defer timer.Stop()

	select {
	case cmd := <-cmdCh:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
	case <-timer.C:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"command": nil})
	case <-clientStopCh:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"command": nil})
	case <-r.Context().Done():
		return
	case <-b.stopCh:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"command": nil})
	}
}

func (b *ControlBridge) HandleReply(w http.ResponseWriter, r *http.Request) {
	if !requireSyncHeader(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxControlReplyBytes)
	var req browserReplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "reply exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if !isValidClientID(req.ClientID) || req.ReqID == "" {
		http.Error(w, "invalid clientId or reqId", http.StatusBadRequest)
		return
	}

	now := time.Now()
	stateChanged := false
	b.mu.Lock()
	if c, ok := b.clients[req.ClientID]; ok {
		c.lastSeen = now
		if req.DocumentID != "" && (c.documentID != req.DocumentID || c.revision != req.Revision) {
			c.documentID = req.DocumentID
			c.revision = req.Revision
			stateChanged = true
		}
	}
	p, ok := b.pending[req.ReqID]
	if ok && p.clientID == req.ClientID {
		delete(b.pending, req.ReqID)
	} else {
		ok = false
	}
	b.mu.Unlock()

	if stateChanged {
		b.notifyDesignState(req.DocumentID, req.Revision)
	}
	if ok {
		select {
		case p.replyCh <- bridgeReply{
			ok:             req.OK,
			result:         req.Result,
			errMsg:         req.Error,
			capturedBase64: req.CapturedBase64,
		}:
		default:
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (b *ControlBridge) HandleDisconnect(w http.ResponseWriter, r *http.Request) {
	if !requireSyncHeader(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req browserDisconnectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if !isValidClientID(req.ClientID) {
		http.Error(w, "invalid clientId", http.StatusBadRequest)
		return
	}

	now := time.Now()
	b.mu.Lock()
	b.disconnected[req.ClientID] = now
	if len(b.disconnected) > 512 {
		for id, ts := range b.disconnected {
			if now.Sub(ts) > controlDisconnectTTL {
				delete(b.disconnected, id)
			}
		}
		if len(b.disconnected) > 512 {
			var oldestID string
			var oldestTS time.Time
			for id, ts := range b.disconnected {
				if oldestID == "" || ts.Before(oldestTS) {
					oldestID = id
					oldestTS = ts
				}
			}
			if oldestID != "" {
				delete(b.disconnected, oldestID)
			}
		}
	}
	if c, ok := b.clients[req.ClientID]; ok {
		c.closeStopLocked()
		delete(b.clients, req.ClientID)
	}
	if b.lastUsedClientID == req.ClientID {
		b.lastUsedClientID = ""
	}
	b.cancelClientPendingLocked(req.ClientID, "browser tab disconnected")
	remaining := len(b.clients)
	b.mu.Unlock()

	if remaining == 0 {
		b.closeAllSubscribers()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func clientTier(c *browserClient) int {
	if c.focused {
		return 2
	}
	if c.visible {
		return 1
	}
	return 0
}

func (b *ControlBridge) pickClientLocked() *browserClient {
	b.pruneStaleClientsLocked(time.Now())
	if len(b.clients) == 0 {
		return nil
	}

	bestTier := -1
	for _, c := range b.clients {
		if t := clientTier(c); t > bestTier {
			bestTier = t
		}
	}

	var sticky *browserClient
	var newest *browserClient
	for _, c := range b.clients {
		if clientTier(c) != bestTier {
			continue
		}
		if c.id == b.lastUsedClientID {
			sticky = c
		}
		if newest == nil || c.lastInteractionMs > newest.lastInteractionMs ||
			(c.lastInteractionMs == newest.lastInteractionMs && c.lastSeen.After(newest.lastSeen)) {
			newest = c
		}
	}

	var chosen *browserClient
	if sticky != nil && (newest == nil || newest.lastInteractionMs <= sticky.lastInteractionMs) {
		chosen = sticky
	} else {
		chosen = newest
	}
	if chosen != nil {
		b.lastUsedClientID = chosen.id
	}
	return chosen
}

func (b *ControlBridge) acceptLoop() {
	defer b.wg.Done()
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			select {
			case <-b.stopCh:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}

		b.mu.Lock()
		if b.closed || b.openTCPConns >= maxControlConnections {
			b.mu.Unlock()
			_ = conn.Close()
			continue
		}
		b.openTCPConns++
		b.tcpConns[conn] = struct{}{}
		b.mu.Unlock()

		b.wg.Add(1)
		go func(c net.Conn) {
			defer b.wg.Done()
			defer func() {
				b.mu.Lock()
				b.openTCPConns--
				delete(b.tcpConns, c)
				b.mu.Unlock()
				_ = c.Close()
			}()
			b.handleTCPConn(c)
		}(conn)
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(line)+len(frag) > maxBytes {
			return nil, errors.New("control line exceeds maximum length")
		}
		line = append(line, frag...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

func (b *ControlBridge) handleTCPConn(conn net.Conn) {
	reader := bufio.NewReaderSize(conn, 64*1024)
	sub := &tcpSubscriber{conn: conn}
	authenticated := false
	subscribed := false

	defer func() {
		if subscribed {
			b.mu.Lock()
			delete(b.subscribers, sub)
			b.mu.Unlock()
		}
		sub.close()
	}()

	for {
		if !authenticated {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		} else {
			_ = conn.SetReadDeadline(time.Time{})
		}

		raw, err := readBoundedLine(reader, maxControlLineBytes)
		if err != nil {
			// Quiet EOF (e.g., Remote::try_connect probing the port).
			if errors.Is(err, io.EOF) && len(bytes.TrimSpace(raw)) == 0 {
				return
			}
			if !authenticated && errors.Is(err, os.ErrDeadlineExceeded) {
				return
			}
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			continue
		}

		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Token  string          `json:"token"`
		}
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			if !authenticated {
				_ = sub.sendJSON(map[string]any{"ok": false, "error": "unauthorized"})
				return
			}
			_ = sub.sendJSON(map[string]any{"id": nil, "ok": false, "error": "invalid JSON request"})
			continue
		}

		if !authenticated {
			if !constantTimeTokenMatch(msg.Token, b.token) {
				_ = sub.sendJSON(map[string]any{"ok": false, "error": "unauthorized"})
				return
			}
			authenticated = true
		}

		idVal := any(nil)
		if len(msg.ID) > 0 {
			idVal = msg.ID
		}
		if msg.Params == nil {
			msg.Params = make(map[string]any)
		}

		var reply map[string]any
		switch msg.Method {
		case "control.capabilities":
			reply = map[string]any{
				"id": idVal,
				"ok": true,
				"result": map[string]any{
					"plugin_tools":      false,
					"screenshot_labels": []string{"bodies"},
				},
			}

		case "control.running":
			b.mu.Lock()
			rows := make([]map[string]any, 0, len(b.pending))
			for _, p := range b.pending {
				rows = append(rows, map[string]any{
					"id":        p.reqID,
					"method":    p.method,
					"running_s": time.Since(p.started).Seconds(),
				})
			}
			b.mu.Unlock()
			reply = map[string]any{
				"id":     idVal,
				"ok":     true,
				"result": map[string]any{"running": rows},
			}

		case "control.pending":
			reply = map[string]any{
				"id":     idVal,
				"ok":     true,
				"result": map[string]any{"pending": nil},
			}

		case "control.cancel":
			if reqID, ok := msg.Params["id"].(string); ok && reqID != "" {
				b.mu.Lock()
				if p, exists := b.pending[reqID]; exists {
					delete(b.pending, reqID)
					p.cancel()
				}
				b.mu.Unlock()
			}
			reply = map[string]any{
				"id": idVal,
				"ok": true,
				"result": map[string]any{
					"cancelled": msg.Params["id"],
					"method":    nil,
					"outcome":   "already",
					"note":      "cancelled any pending bridge request",
				},
			}

		default:
			res, errMsg := b.dispatchToBrowser(msg.Method, msg.Params)
			if errMsg != "" {
				reply = map[string]any{
					"id":    idVal,
					"ok":    false,
					"error": errMsg,
				}
			} else {
				var parsed any
				if len(res) == 0 {
					parsed = nil
				} else if err := json.Unmarshal(res, &parsed); err != nil {
					parsed = string(res)
				}
				reply = map[string]any{
					"id":     idVal,
					"ok":     true,
					"result": parsed,
				}
				if msg.Method == "control.subscribe" {
					if m, ok := parsed.(map[string]any); ok {
						docID, _ := m["document_id"].(string)
						rev := int64(0)
						if rf, ok := m["revision"].(float64); ok {
							rev = int64(rf)
						}
						b.mu.Lock()
						sub.lastDoc = docID
						sub.lastRev = rev
						sub.hasState = docID != ""
						b.subscribers[sub] = struct{}{}
						subscribed = true
						b.mu.Unlock()
					}
				}
			}
		}

		if err := sub.sendJSON(reply); err != nil {
			return
		}
	}
}

func timeoutForControlMethod(method string) time.Duration {
	switch method {
	case "engine.batch", "engine.script", "ui.render":
		return 180 * time.Second
	case "control.subscribe", "mcp.options", "document.revision":
		return 10 * time.Second
	case "ui.screenshot":
		return 15 * time.Second
	default:
		return 60 * time.Second
	}
}

func asFiniteFloat(v any) (float64, bool) {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case float32:
		f = float64(n)
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return 0, false
		}
		f = parsed
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func sanitizeSnapshotCameraJSON(raw json.RawMessage) (string, bool) {
	var cam map[string]any
	if err := json.Unmarshal(raw, &cam); err != nil || cam == nil {
		return "", false
	}
	targetRaw, ok := cam["target"].([]any)
	if !ok || len(targetRaw) != 3 {
		return "", false
	}
	target := make([]float64, 3)
	for i := 0; i < 3; i++ {
		f, ok := asFiniteFloat(targetRaw[i])
		if !ok {
			return "", false
		}
		target[i] = f
	}
	yaw, ok := asFiniteFloat(cam["yaw"])
	if !ok {
		return "", false
	}
	pitch, ok := asFiniteFloat(cam["pitch"])
	if !ok {
		return "", false
	}
	lim := math.Pi/2 - 1e-6
	if pitch > lim {
		pitch = lim
	} else if pitch < -lim {
		pitch = -lim
	}
	distance, ok := asFiniteFloat(cam["distance"])
	if !ok || distance <= 0 || distance > 1e15 {
		return "", false
	}

	out := map[string]any{
		"target":   target,
		"yaw":      yaw,
		"pitch":    pitch,
		"distance": distance,
	}
	if fovRaw, exists := cam["fov"]; exists {
		if fovRaw == nil {
			out["fov"] = 0.0
		} else if fov, ok := asFiniteFloat(fovRaw); ok && fov >= 0 && fov < math.Pi {
			out["fov"] = fov
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func (b *ControlBridge) handleUIRender(rawParams map[string]any) (json.RawMessage, string) {
	if strings.TrimSpace(b.cliBin) == "" {
		return nil, "server-side model renderer unavailable"
	}

	var target *captureTarget
	rawPath, _ := rawParams["path"].(string)
	rawPath = strings.TrimSpace(rawPath)
	if rawPath != "" {
		t, err := b.resolveAllowedServerPath(rawPath, true, false)
		if err != nil {
			return nil, err.Error()
		}
		target = t
	}

	width := 960
	if v, ok := rawParams["width"]; ok && v != nil {
		f, ok := asFiniteFloat(v)
		if !ok {
			return nil, "invalid render width"
		}
		width = int(f)
	}
	if width < 16 {
		width = 16
	} else if width > 8192 {
		width = 8192
	}

	height := 600
	if v, ok := rawParams["height"]; ok && v != nil {
		f, ok := asFiniteFloat(v)
		if !ok {
			return nil, "invalid render height"
		}
		height = int(f)
	}
	if height < 16 {
		height = 16
	} else if height > 8192 {
		height = 8192
	}

	supersample := 0
	if v, exists := rawParams["supersample"]; exists && v != nil {
		f, ok := asFiniteFloat(v)
		if !ok || (f != 1 && f != 2) {
			return nil, "`supersample` must be 1 or 2"
		}
		supersample = int(f)
	}

	wantLabels := false
	if v, exists := rawParams["labels"]; exists && v != nil {
		s, ok := v.(string)
		if !ok || (s != "" && s != "bodies") {
			return nil, `screenshot: labels must be "bodies"`
		}
		wantLabels = s == "bodies"
	}

	scopeParams := map[string]any{}
	if docVal, ok := rawParams["document"]; ok && docVal != nil {
		scopeParams["document"] = docVal
	}

	expRaw, errMsg := b.dispatchToBrowser("document.export", scopeParams)
	if errMsg != "" {
		return nil, errMsg
	}
	var exported struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(expRaw, &exported); err != nil || strings.TrimSpace(exported.Text) == "" {
		return nil, "browser did not return design JSON for document.export"
	}

	camJSON := ""
	if camRaw, camErr := b.dispatchToBrowser("ui.camera", scopeParams); camErr == "" && len(camRaw) > 0 {
		if sanitized, ok := sanitizeSnapshotCameraJSON(camRaw); ok {
			camJSON = sanitized
		}
	}

	tmpDoc, err := os.CreateTemp(b.scratchRoot, "render-doc-*.json")
	if err != nil {
		return nil, fmt.Sprintf("creating temp design file: %v", err)
	}
	tmpDocPath := tmpDoc.Name()
	defer os.Remove(tmpDocPath)
	if err := tmpDoc.Chmod(0o600); err != nil {
		_ = tmpDoc.Close()
		return nil, fmt.Sprintf("chmod temp design file: %v", err)
	}
	if _, err := tmpDoc.WriteString(exported.Text); err != nil {
		_ = tmpDoc.Close()
		return nil, fmt.Sprintf("writing temp design file: %v", err)
	}
	if err := tmpDoc.Close(); err != nil {
		return nil, fmt.Sprintf("closing temp design file: %v", err)
	}

	tmpOut, err := os.CreateTemp(b.scratchRoot, "render-out-*.png")
	if err != nil {
		return nil, fmt.Sprintf("creating temp render output: %v", err)
	}
	tmpOutPath := tmpOut.Name()
	_ = tmpOut.Close()
	defer os.Remove(tmpOutPath)

	args := []string{
		"snapshot",
		"--in", tmpDocPath,
		"--out", tmpOutPath,
		"--width", strconv.Itoa(width),
		"--height", strconv.Itoa(height),
	}
	if camJSON != "" {
		args = append(args, "--camera", camJSON)
	}
	if grid, ok := rawParams["grid"].(bool); ok && !grid {
		args = append(args, "--no-grid")
	}
	if axes, ok := rawParams["axes"].(bool); ok && !axes {
		args = append(args, "--no-axes")
	}
	if transparent, ok := rawParams["transparent"].(bool); ok && transparent {
		args = append(args, "--transparent")
	}
	if supersample > 0 {
		args = append(args, "--supersample", strconv.Itoa(supersample))
	}
	if wantLabels {
		args = append(args, "--labels", "bodies")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.cliBin, args...)
	cmd.Dir = b.designsDir
	cmd.Env = upsertEnv(os.Environ(), map[string]string{
		"HOME":            mcpHomeDir,
		"XDG_CACHE_HOME":  mcpCacheDir,
		"XDG_RUNTIME_DIR": mcpRuntimeDir,
		"TMPDIR":          b.scratchRoot,
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return nil, fmt.Sprintf("render failed: %s", detail)
		}
		return nil, fmt.Sprintf("render failed: %v", err)
	}

	pngBytes, err := os.ReadFile(tmpOutPath)
	if err != nil {
		return nil, fmt.Sprintf("reading rendered PNG: %v", err)
	}
	if len(pngBytes) == 0 {
		return nil, "render produced empty PNG output"
	}

	if target != nil {
		if target.inScratch {
			err = writeFileAtomicPrivate(target.absPath, pngBytes, 0o600)
		} else if b.saveDesignFn != nil && target.relDesign != "" {
			_, err = b.saveDesignFn(target.relDesign, pngBytes)
		} else {
			err = writeFileAtomicPrivate(target.absPath, pngBytes, 0o644)
		}
		if err != nil {
			return nil, fmt.Sprintf("saving rendered PNG: %v", err)
		}
	}

	resultObj := make(map[string]any)
	if outBytes := bytes.TrimSpace(stdout.Bytes()); len(outBytes) > 0 {
		_ = json.Unmarshal(outBytes, &resultObj)
	}
	resultObj["bytes"] = len(pngBytes)
	resultObj["width"] = width
	resultObj["height"] = height
	if target != nil {
		resultObj["path"] = rawPath
	} else {
		delete(resultObj, "path")
	}

	resRaw, err := json.Marshal(resultObj)
	if err != nil {
		return nil, fmt.Sprintf("encoding render reply: %v", err)
	}
	return resRaw, ""
}

func (b *ControlBridge) dispatchToBrowser(method string, rawParams map[string]any) (json.RawMessage, string) {
	if method == "ui.render" {
		return b.handleUIRender(rawParams)
	}

	cmd, target, err := b.prepareBrowserCommand(method, rawParams)
	if err != nil {
		return nil, err.Error()
	}

	reqID := fmt.Sprintf("r-%d", b.reqSeq.Add(1))
	cmd.ReqID = reqID

	timeout := timeoutForControlMethod(method)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	replyCh := make(chan bridgeReply, 1)

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, "control bridge is shutting down"
	}
	client := b.pickClientLocked()
	if client == nil {
		b.mu.Unlock()
		return nil, "no browser tab is connected"
	}
	p := &pendingBridgeReq{
		reqID:    reqID,
		clientID: client.id,
		method:   method,
		replyCh:  replyCh,
		cancel:   cancel,
		started:  time.Now(),
	}
	b.pending[reqID] = p
	cmdCh := client.cmdCh
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		if cur, ok := b.pending[reqID]; ok && cur == p {
			delete(b.pending, reqID)
		}
		b.mu.Unlock()
	}()

	select {
	case cmdCh <- cmd:
	case <-ctx.Done():
		return nil, fmt.Sprintf("timeout queueing %s to browser tab", method)
	case <-b.stopCh:
		return nil, "control bridge is shutting down"
	}

	select {
	case rep := <-replyCh:
		if !rep.ok {
			if rep.errMsg == "" {
				return nil, "browser command failed"
			}
			return nil, rep.errMsg
		}
		if target != nil && cmd.CaptureDownloadName != "" {
			if err := b.persistCapturedFile(target, rep.capturedBase64); err != nil {
				return nil, err.Error()
			}
		}
		return rep.result, ""
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, "request cancelled or browser tab disconnected"
		}
		return nil, fmt.Sprintf("timeout waiting for browser tab to complete %s", method)
	case <-b.stopCh:
		return nil, "control bridge is shutting down"
	}
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return make(map[string]any)
	}
	b, err := json.Marshal(src)
	if err != nil {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil || out == nil {
		return make(map[string]any)
	}
	return out
}

func stripCallerScopeParams(params map[string]any) {
	if params == nil {
		return
	}
	delete(params, "allow_paths")
	delete(params, "design_folders")
	if steps, ok := params["commands"].([]any); ok {
		for _, item := range steps {
			if step, ok := item.(map[string]any); ok {
				if sub, ok := step["params"].(map[string]any); ok {
					delete(sub, "allow_paths")
					delete(sub, "design_folders")
				}
			}
		}
	}
}

func isWithinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return true
}

func evalPathWithExistingParent(absPath string) (string, error) {
	absPath = filepath.Clean(absPath)
	cur := absPath
	var tail []string
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", errSymlinkOrNonRegular
			}
			evalBase, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, evalBase)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func (b *ControlBridge) resolveAllowedServerPath(rawPath string, allowScratch bool, mustExist bool) (*captureTarget, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return nil, errors.New("path must not be empty")
	}
	if strings.ContainsRune(rawPath, '\x00') || strings.ContainsRune(rawPath, '\\') {
		return nil, errors.New("invalid path")
	}

	designsAbs, err := filepath.Abs(b.designsDir)
	if err != nil {
		return nil, err
	}
	designsEval := designsAbs
	if ev, err := filepath.EvalSymlinks(designsAbs); err == nil {
		designsEval = ev
	}

	scratchAbs, err := filepath.Abs(b.scratchRoot)
	if err != nil {
		return nil, err
	}
	scratchEval := scratchAbs
	if ev, err := filepath.EvalSymlinks(scratchAbs); err == nil {
		scratchEval = ev
	}

	var candidate string
	if filepath.IsAbs(rawPath) {
		candidate = filepath.Clean(rawPath)
		if designsAbs != "/data/designs" && (candidate == "/data/designs" || strings.HasPrefix(candidate, "/data/designs/")) {
			rel := strings.TrimPrefix(candidate, "/data/designs/")
			candidate = filepath.Join(designsAbs, filepath.FromSlash(rel))
		}
	} else {
		candidate = filepath.Clean(filepath.Join(designsAbs, filepath.FromSlash(rawPath)))
	}

	if allowScratch && (isWithinDir(scratchAbs, candidate) || isWithinDir(scratchEval, candidate)) {
		evalCand, err := evalPathWithExistingParent(candidate)
		if err != nil {
			return nil, fmt.Errorf("path rejected: %w", err)
		}
		if !isWithinDir(scratchEval, evalCand) {
			return nil, errors.New("path escapes scratch directory")
		}
		if mustExist {
			info, err := os.Lstat(evalCand)
			if err != nil || !info.Mode().IsRegular() {
				return nil, errors.New("file not found")
			}
		}
		return &captureTarget{absPath: evalCand, inScratch: true}, nil
	}

	var rel string
	if isWithinDir(designsAbs, candidate) {
		rel, err = filepath.Rel(designsAbs, candidate)
	} else if isWithinDir(designsEval, candidate) {
		rel, err = filepath.Rel(designsEval, candidate)
	} else {
		return nil, errors.New("path is outside allowed directories")
	}
	if err != nil {
		return nil, errors.New("path is outside allowed directories")
	}
	relSlash := filepath.ToSlash(rel)
	if err := ValidateDesignPath(relSlash); err != nil {
		return nil, err
	}
	safeAbs, err := resolveSafeDesignPath(b.designsDir, relSlash, false)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || mustExist) {
		return nil, err
	}
	if errors.Is(err, os.ErrNotExist) {
		safeAbs = filepath.Join(designsAbs, filepath.FromSlash(relSlash))
	}
	if mustExist {
		info, err := os.Lstat(safeAbs)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("target path is not a regular file")
		}
	}
	return &captureTarget{absPath: safeAbs, relDesign: relSlash, inScratch: false}, nil
}

func safeCaptureBase(name string) string {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	if base == "" || base == "." || base == ".." || strings.HasPrefix(base, ".") {
		return "capture.bin"
	}
	var out strings.Builder
	for i := 0; i < len(base) && i < 120; i++ {
		c := base[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			out.WriteByte(c)
		} else {
			out.WriteByte('_')
		}
	}
	if out.Len() == 0 {
		return "capture.bin"
	}
	return out.String()
}

func isMutatingSaveOrExportCommand(cmdName string) (isSave bool, isExport bool) {
	lc := strings.ToLower(strings.TrimSpace(cmdName))
	switch lc {
	case "file.save", "file.save_as":
		return true, false
	case "file.export":
		return false, true
	}
	if strings.HasPrefix(lc, "export.") {
		return false, true
	}
	return false, false
}

func isOpenOrInsertCommand(cmdName string) bool {
	lc := strings.ToLower(strings.TrimSpace(cmdName))
	switch lc {
	case "doc.open", "file.open", "file.insert_step", "file.insert_mesh", "pointcloud.insert":
		return true
	default:
		return false
	}
}

func (b *ControlBridge) prepareBrowserCommand(method string, rawParams map[string]any) (*bridgeCommand, *captureTarget, error) {
	params := cloneMap(rawParams)
	stripCallerScopeParams(params)

	cmd := &bridgeCommand{
		Method: method,
		Params: params,
	}

	switch method {
	case "ui.screenshot", "ui.render":
		if pStr, ok := params["path"].(string); ok && strings.TrimSpace(pStr) != "" {
			target, err := b.resolveAllowedServerPath(pStr, true, false)
			if err != nil {
				return nil, nil, err
			}
			capName := fmt.Sprintf("__mcp_bridge_%d_%s", b.reqSeq.Add(1), safeCaptureBase(pStr))
			cmd.CaptureDownloadName = capName
			params["path"] = "/downloads/" + capName
			return cmd, target, nil
		}
		return cmd, nil, nil

	case "engine.execute", "command":
		cmdName, _ := params["command"].(string)
		if cmdName == "" {
			cmdName, _ = params["id"].(string)
		}
		inner, _ := params["params"].(map[string]any)
		if inner == nil {
			inner = make(map[string]any)
			params["params"] = inner
		}
		target, err := b.rewriteCommandParams(cmd, cmdName, inner)
		if err != nil {
			return nil, nil, err
		}
		return cmd, target, nil

	case "engine.batch", "engine.script":
		var capture *captureTarget
		if steps, ok := params["commands"].([]any); ok {
			for _, item := range steps {
				step, ok := item.(map[string]any)
				if !ok {
					continue
				}
				stepCmd, _ := step["command"].(string)
				if stepCmd == "" {
					stepCmd, _ = step["id"].(string)
				}
				inner, _ := step["params"].(map[string]any)
				if inner == nil {
					inner = make(map[string]any)
					step["params"] = inner
				}
				isSave, isExport := isMutatingSaveOrExportCommand(stepCmd)
				if isSave || isExport {
					pStr, _ := inner["path"].(string)
					if strings.TrimSpace(pStr) == "" && isSave {
						cmd.AwaitWrites = true
						continue
					}
					if capture != nil {
						return nil, nil, errors.New("multiple subfolder saves or exports in a single batch are not supported; call them separately")
					}
				}
				stepTarget, err := b.rewriteCommandParams(cmd, stepCmd, inner)
				if err != nil {
					return nil, nil, err
				}
				if stepTarget != nil {
					capture = stepTarget
				}
			}
		}
		return cmd, capture, nil

	default:
		return cmd, nil, nil
	}
}

func (b *ControlBridge) rewriteCommandParams(cmd *bridgeCommand, cmdName string, inner map[string]any) (*captureTarget, error) {
	if isOpenOrInsertCommand(cmdName) {
		pStr, _ := inner["path"].(string)
		if strings.TrimSpace(pStr) == "" {
			return nil, nil
		}
		target, err := b.resolveAllowedServerPath(pStr, false, true)
		if err != nil {
			return nil, err
		}
		cmd.OpenRelPath = target.relDesign
		cmd.OpenCommand = strings.ToLower(strings.TrimSpace(cmdName))
		return nil, nil
	}

	isSave, isExport := isMutatingSaveOrExportCommand(cmdName)
	if !isSave && !isExport {
		return nil, nil
	}
	pStr, _ := inner["path"].(string)
	if strings.TrimSpace(pStr) == "" {
		if isSave {
			cmd.AwaitWrites = true
		}
		return nil, nil
	}

	target, err := b.resolveAllowedServerPath(pStr, false, false)
	if err != nil {
		return nil, err
	}
	if isSave && !strings.Contains(target.relDesign, "/") {
		cmd.SaveOpfsName = target.relDesign
		cmd.AwaitWrites = true
		inner["path"] = "/opfs/" + target.relDesign
		return nil, nil
	}

	capName := fmt.Sprintf("__mcp_bridge_%d_%s", b.reqSeq.Add(1), safeCaptureBase(target.relDesign))
	cmd.CaptureDownloadName = capName
	if isSave {
		cmd.SaveSubfolderRelPath = target.relDesign
	}
	inner["path"] = "/downloads/" + capName
	return target, nil
}

func (b *ControlBridge) persistCapturedFile(target *captureTarget, b64 string) error {
	if b64 == "" {
		return errors.New("browser did not return captured file data")
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("decoding captured file data: %w", err)
	}
	if target.inScratch {
		return writeFileAtomicPrivate(target.absPath, data, 0o600)
	}
	if b.saveDesignFn != nil && target.relDesign != "" {
		_, err := b.saveDesignFn(target.relDesign, data)
		return err
	}
	return writeFileAtomicPrivate(target.absPath, data, 0o644)
}

func writeFileAtomicPrivate(absPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mcp-cap-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// mcpSessionRouter presents stable virtual Mcp-Session-Id tokens ("scv1-<hex>") to external MCP
// clients while transparently routing calls between the warm headless and live-browser backends.
type mcpSessionRouter struct {
	token     string
	transport *http.Transport
	client    *http.Client

	mu       sync.Mutex
	sessions map[string]*virtualMCPSession
}

type virtualMCPSession struct {
	mu             sync.Mutex
	id             string
	initBody       []byte
	initAccept     string
	headlessRealID string
	liveRealID     string
	lastUsed       time.Time
}

func (vs *virtualMCPSession) realID(backend string) string {
	if backend == "live" {
		return vs.liveRealID
	}
	return vs.headlessRealID
}

func (vs *virtualMCPSession) setRealID(backend, id string) {
	if backend == "live" {
		vs.liveRealID = id
	} else {
		vs.headlessRealID = id
	}
}

func newMCPSessionRouter(token string, transport *http.Transport) *mcpSessionRouter {
	return &mcpSessionRouter{
		token:     token,
		transport: transport,
		client:    &http.Client{Transport: transport},
		sessions:  make(map[string]*virtualMCPSession),
	}
}

func newVirtualSessionID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "scv1-" + hex.EncodeToString(buf[:]), nil
}

func isInitializeJSON(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var msg struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return false
	}
	return msg.Method == "initialize" && len(bytes.TrimSpace(msg.ID)) > 0 && string(bytes.TrimSpace(msg.ID)) != "null"
}

func isInitializedNotification(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var msg struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return false
	}
	trimmedID := bytes.TrimSpace(msg.ID)
	return msg.Method == "notifications/initialized" && (len(trimmedID) == 0 || string(trimmedID) == "null")
}

func (rt *mcpSessionRouter) createSessionLocked(initBody []byte, accept, backend, realID string) (*virtualMCPSession, error) {
	if len(rt.sessions) >= maxVirtualSessions {
		var oldestID string
		var oldestTime time.Time
		for id, s := range rt.sessions {
			if oldestID == "" || s.lastUsed.Before(oldestTime) {
				oldestID = id
				oldestTime = s.lastUsed
			}
		}
		if oldestID != "" {
			delete(rt.sessions, oldestID)
		}
	}
	vid, err := newVirtualSessionID()
	if err != nil {
		return nil, err
	}
	vs := &virtualMCPSession{
		id:         vid,
		initBody:   append([]byte(nil), initBody...),
		initAccept: accept,
		lastUsed:   time.Now(),
	}
	vs.setRealID(backend, realID)
	rt.sessions[vid] = vs
	return vs, nil
}

func (rt *mcpSessionRouter) initBackendSession(ctx context.Context, targetURL *url.URL, initBody []byte, accept string) (string, error) {
	if accept == "" {
		accept = "application/json, text/event-stream"
	}
	endpoint := targetURL.ResolveReference(&url.URL{Path: "/mcp"}).String()

	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(initBody))
	if err != nil {
		return "", err
	}
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", accept)
	initReq.Header.Set("Authorization", "Bearer "+rt.token)

	resp, err := rt.client.Do(initReq)
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("backend initialize returned HTTP %d", resp.StatusCode)
	}
	realID := resp.Header.Get("Mcp-Session-Id")
	if realID == "" {
		return "", errors.New("backend initialize missing Mcp-Session-Id header")
	}

	notifBody := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	notifReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(notifBody))
	if err == nil {
		notifReq.Header.Set("Content-Type", "application/json")
		notifReq.Header.Set("Accept", accept)
		notifReq.Header.Set("Authorization", "Bearer "+rt.token)
		notifReq.Header.Set("Mcp-Session-Id", realID)
		if nResp, nErr := rt.client.Do(notifReq); nErr == nil {
			_, _ = io.Copy(io.Discard, nResp.Body)
			_ = nResp.Body.Close()
		}
	}
	return realID, nil
}

func (rt *mcpSessionRouter) deleteBackendSession(targetURL *url.URL, realID string) {
	if targetURL == nil || realID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint := targetURL.ResolveReference(&url.URL{Path: "/mcp"}).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+rt.token)
	req.Header.Set("Mcp-Session-Id", realID)
	resp, err := rt.client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func (rt *mcpSessionRouter) copyResponse(w http.ResponseWriter, resp *http.Response, sessionIDOverride string) {
	h := w.Header()
	for k, vals := range resp.Header {
		switch strings.ToLower(k) {
		case "content-length", "connection", "keep-alive", "transfer-encoding", "mcp-session-id":
			continue
		default:
			for _, v := range vals {
				h.Add(k, v)
			}
		}
	}
	if sessionIDOverride != "" {
		h.Set("Mcp-Session-Id", sessionIDOverride)
	} else if rid := resp.Header.Get("Mcp-Session-Id"); rid != "" {
		h.Set("Mcp-Session-Id", rid)
	}
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
}

func (rt *mcpSessionRouter) forwardRequest(r *http.Request, targetURL *url.URL, body []byte, realID string) (*http.Response, error) {
	endpoint := targetURL.ResolveReference(&url.URL{Path: "/mcp"}).String()
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, endpoint, bodyReader)
	if err != nil {
		return nil, err
	}
	for k, vals := range r.Header {
		switch strings.ToLower(k) {
		case "host", "origin", "authorization", "content-length", "connection", "mcp-session-id":
			continue
		default:
			for _, v := range vals {
				outReq.Header.Add(k, v)
			}
		}
	}
	outReq.Header.Set("Authorization", "Bearer "+rt.token)
	if realID != "" {
		outReq.Header.Set("Mcp-Session-Id", realID)
	}
	return rt.client.Do(outReq)
}

func (rt *mcpSessionRouter) serveHTTP(w http.ResponseWriter, r *http.Request, targetURL *url.URL, backendKey string, headlessURL, liveURL *url.URL) {
	var body []byte
	if r.Method == http.MethodPost && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxControlReqBody)
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed reading request body"})
			return
		}
	}

	incomingSID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))

	if r.Method == http.MethodDelete && incomingSID != "" {
		rt.mu.Lock()
		vs, ok := rt.sessions[incomingSID]
		if ok {
			delete(rt.sessions, incomingSID)
		}
		rt.mu.Unlock()
		if ok {
			vs.mu.Lock()
			hID, lID := vs.headlessRealID, vs.liveRealID
			vs.mu.Unlock()
			rt.deleteBackendSession(headlessURL, hID)
			rt.deleteBackendSession(liveURL, lID)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasPrefix(incomingSID, "scv1-") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
	}

	if r.Method == http.MethodPost && isInitializeJSON(body) && incomingSID == "" {
		resp, err := rt.forwardRequest(r, targetURL, body, "")
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("[mcp-proxy] upstream error: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend request failed"})
			return
		}
		defer resp.Body.Close()

		realID := resp.Header.Get("Mcp-Session-Id")
		if resp.StatusCode == http.StatusOK && realID != "" {
			rt.mu.Lock()
			vs, err := rt.createSessionLocked(body, r.Header.Get("Accept"), backendKey, realID)
			rt.mu.Unlock()
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed creating session"})
				return
			}
			rt.copyResponse(w, resp, vs.id)
			return
		}
		rt.copyResponse(w, resp, "")
		return
	}

	if incomingSID == "" {
		resp, err := rt.forwardRequest(r, targetURL, body, "")
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("[mcp-proxy] upstream error: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend request failed"})
			return
		}
		defer resp.Body.Close()
		rt.copyResponse(w, resp, "")
		return
	}

	rt.mu.Lock()
	vs, found := rt.sessions[incomingSID]
	if found {
		vs.lastUsed = time.Now()
	}
	rt.mu.Unlock()

	if !found {
		if strings.HasPrefix(incomingSID, "scv1-") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		resp, err := rt.forwardRequest(r, targetURL, body, incomingSID)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("[mcp-proxy] upstream error: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend request failed"})
			return
		}
		defer resp.Body.Close()
		rt.copyResponse(w, resp, incomingSID)
		return
	}

	vs.mu.Lock()
	realID := vs.realID(backendKey)
	initBody := vs.initBody
	initAccept := vs.initAccept
	lazyInited := false
	if realID == "" {
		var err error
		realID, err = rt.initBackendSession(r.Context(), targetURL, initBody, initAccept)
		if err != nil {
			vs.mu.Unlock()
			log.Printf("[mcp-proxy] lazy session init on %s failed: %v", backendKey, err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend session initialization failed"})
			return
		}
		vs.setRealID(backendKey, realID)
		lazyInited = true
	}
	vs.mu.Unlock()

	if lazyInited && r.Method == http.MethodPost && isInitializedNotification(body) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Mcp-Session-Id", vs.id)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	resp, err := rt.forwardRequest(r, targetURL, body, realID)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		log.Printf("[mcp-proxy] upstream error: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend request failed"})
		return
	}

	if resp.StatusCode == http.StatusNotFound && !lazyInited {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		vs.mu.Lock()
		newRealID, initErr := rt.initBackendSession(r.Context(), targetURL, initBody, initAccept)
		if initErr == nil {
			vs.setRealID(backendKey, newRealID)
		}
		vs.mu.Unlock()
		if initErr != nil {
			log.Printf("[mcp-proxy] session re-init on %s failed: %v", backendKey, initErr)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend session refresh failed"})
			return
		}
		resp, err = rt.forwardRequest(r, targetURL, body, newRealID)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("[mcp-proxy] upstream retry error: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "MCP backend request failed"})
			return
		}
	}
	defer resp.Body.Close()
	rt.copyResponse(w, resp, vs.id)
}
