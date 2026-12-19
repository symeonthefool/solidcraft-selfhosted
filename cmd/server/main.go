package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	defaultListenAddr = ":8080"
	defaultSiteDir    = "/srv/solidcraft"
	defaultDataDir    = "/data"
	defaultMaxBackups = 20
	defaultMaxFileMB  = 256
	defaultCLIBin     = "/usr/local/bin/solidcraft-cli"
	maxPrefsBytes     = 8 << 20
	gzipMinBytes      = 1024
	minMCPTokenLen    = 16
	maxPathBytes      = 1024
	maxPathSegments   = 16
	maxDirSegments    = maxPathSegments - 1
	mcpHomeDir        = "/tmp/solidcraft-home"
	mcpCacheDir       = "/tmp/solidcraft-cache"
	mcpRuntimeDir     = "/tmp/solidcraft-runtime"
)

var (
	immutableAssetRe = regexp.MustCompile(`-[0-9a-f]{8,16}\.(js|css)$`)
	backupSnapshotRe = regexp.MustCompile(`^\d{8}T\d{6}\.\d{3}Z_`)
	reservedFiles    = map[string]bool{
		"recovery.sc":         true,
		"recovery.solidcraft": true,
		"recovery.json":       true,
	}
	reservedDirs = map[string]bool{
		"display-cache":   true,
		"__local_imports": true,
	}
	allowedPrefKeys = map[string]bool{
		"solidcraft.prefs":        true,
		"rc:solidcraft.prefs":     true,
		"edge:solidcraft.prefs":   true,
		"solidcraft.loading-tone": true,
		"solidcraft.view-memory":  true,
	}
)

type Config struct {
	ListenAddr           string
	SiteDir              string
	DataDir              string
	MaxBackups           int
	MaxFileBytes         int64
	MCPEnabled           bool
	MCPToken             string
	CLIBin               string
	MCPRenderGPU         string
	MCPSessionDesigns    bool
	MCPCompact           bool
	MCPBackendURL        string
	DisableMCPLiveBridge bool
}

type GPUStatus struct {
	Policy   string `json:"policy,omitempty"`
	LandsOn  string `json:"landsOn,omitempty"`
	Renderer string `json:"renderer,omitempty"`
	Chosen   any    `json:"chosen,omitempty"`
	Error    string `json:"error,omitempty"`
}

type MCPHealthStatus struct {
	Enabled     bool       `json:"enabled"`
	Ready       bool       `json:"ready"`
	RenderGPU   bool       `json:"renderGpu"`
	Mode        string     `json:"mode,omitempty"`
	LiveClients int        `json:"liveClients"`
	GPU         *GPUStatus `json:"gpu,omitempty"`
}

type FileEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Sha256  string `json:"sha256"`
	MtimeMs int64  `json:"mtimeMs"`
}

type PrefsState struct {
	Revision int64             `json:"revision"`
	Items    map[string]string `json:"items"`
}

type StateResponse struct {
	Files       []FileEntry `json:"files"`
	Dirs        []string    `json:"dirs"`
	Prefs       PrefsState  `json:"prefs"`
	AppVersion  string      `json:"appVersion,omitempty"`
	SyncVersion string      `json:"syncVersion,omitempty"`
}

type MkdirRequest struct {
	Path string `json:"path"`
}

type PutFileResponse struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	Sha256       string `json:"sha256"`
	MtimeMs      int64  `json:"mtimeMs"`
	Unchanged    bool   `json:"unchanged,omitempty"`
	ConflictCopy string `json:"conflictCopy,omitempty"`
}

type RenameFileRequest struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Overwrite bool   `json:"overwrite"`
}

type RenameFileResponse struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Size    int64  `json:"size"`
	Sha256  string `json:"sha256"`
	MtimeMs int64  `json:"mtimeMs"`
}

type BackupEntry struct {
	Design     string `json:"design"`
	BackupFile string `json:"backupFile"`
	Size       int64  `json:"size"`
	MtimeMs    int64  `json:"mtimeMs"`
}

type shaCacheEntry struct {
	size      int64
	mtimeNano int64
	sha256    string
}

type Server struct {
	cfg             Config
	designsDir      string
	backupsDir      string
	prefsPath       string
	mcpTokenPath    string
	upstreamVersion string
	appVersion      string
	syncVersion     string

	fileMu   sync.RWMutex
	shaMu    sync.RWMutex
	shaCache map[string]shaCacheEntry

	prefsMu sync.RWMutex
	prefs   PrefsState

	mcpToken       string
	mcpTokenSource string
	gpuStatus      *GPUStatus
	mcpTransport   *http.Transport

	mcpMu              sync.RWMutex
	mcpTargetURL       *url.URL
	mcpReady           bool
	mcpRenderGPU       bool
	mcpReadyCh         chan struct{}
	mcpLiveTargetURL   *url.URL
	mcpLiveReady       bool
	mcpClosed          bool
	controlBridge      *ControlBridge
	mcpRouter          *mcpSessionRouter
	stopCh             chan struct{}
	supervisorDone     chan struct{}
	liveSupervisorDone chan struct{}
	bgWg               sync.WaitGroup
	closeOnce          sync.Once
}

func loadConfig() (Config, error) {
	cfg := Config{
		ListenAddr:    envOr("SOLIDCRAFT_LISTEN", defaultListenAddr),
		SiteDir:       envOr("SOLIDCRAFT_SITE_DIR", defaultSiteDir),
		DataDir:       envOr("SOLIDCRAFT_DATA_DIR", defaultDataDir),
		MaxBackups:    defaultMaxBackups,
		MaxFileBytes:  defaultMaxFileMB << 20,
		MCPEnabled:    true,
		MCPToken:      strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_TOKEN")),
		CLIBin:        envOr("SOLIDCRAFT_CLI_BIN", defaultCLIBin),
		MCPRenderGPU:  "auto",
		MCPBackendURL: strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_BACKEND_URL")),
	}

	if v := strings.TrimSpace(os.Getenv("SOLIDCRAFT_MAX_BACKUPS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MAX_BACKUPS %q: must be >= 0", v)
		}
		cfg.MaxBackups = n
	}

	if v := strings.TrimSpace(os.Getenv("SOLIDCRAFT_MAX_FILE_MB")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MAX_FILE_MB %q: must be > 0", v)
		}
		cfg.MaxFileBytes = n << 20
	}

	if v := strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_ENABLED")); v != "" {
		b, err := parseBoolEnv(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MCP_ENABLED %q: %w", v, err)
		}
		cfg.MCPEnabled = b
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_RENDER_GPU"))); v != "" {
		switch v {
		case "auto", "true", "false":
			cfg.MCPRenderGPU = v
		default:
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MCP_RENDER_GPU %q: must be auto, true, or false", v)
		}
	}

	if v := strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_SESSION_DESIGNS")); v != "" {
		b, err := parseBoolEnv(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MCP_SESSION_DESIGNS %q: %w", v, err)
		}
		cfg.MCPSessionDesigns = b
	}

	if v := strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_COMPACT")); v != "" {
		b, err := parseBoolEnv(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MCP_COMPACT %q: %w", v, err)
		}
		cfg.MCPCompact = b
	}

	if v := strings.TrimSpace(os.Getenv("SOLIDCRAFT_MCP_LIVE_BRIDGE")); v != "" {
		b, err := parseBoolEnv(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid SOLIDCRAFT_MCP_LIVE_BRIDGE %q: %w", v, err)
		}
		cfg.DisableMCPLiveBridge = !b
	}

	return cfg, nil
}

func parseBoolEnv(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, errors.New("expected true/false/1/0")
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func NewServer(cfg Config) (*Server, error) {
	designsDir := filepath.Join(cfg.DataDir, "designs")
	backupsDir := filepath.Join(cfg.DataDir, "backups")
	if err := os.MkdirAll(designsDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating designs dir: %w", err)
	}
	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating backups dir: %w", err)
	}
	if cfg.MCPEnabled {
		if strings.TrimSpace(cfg.CLIBin) == "" {
			cfg.CLIBin = defaultCLIBin
		}
		switch strings.ToLower(strings.TrimSpace(cfg.MCPRenderGPU)) {
		case "":
			cfg.MCPRenderGPU = "auto"
		case "auto", "true", "false":
			cfg.MCPRenderGPU = strings.ToLower(strings.TrimSpace(cfg.MCPRenderGPU))
		default:
			return nil, fmt.Errorf("invalid MCPRenderGPU %q: must be auto, true, or false", cfg.MCPRenderGPU)
		}
	}

	s := &Server{
		cfg:                cfg,
		designsDir:         designsDir,
		backupsDir:         backupsDir,
		prefsPath:          filepath.Join(cfg.DataDir, "prefs.json"),
		mcpTokenPath:       filepath.Join(cfg.DataDir, "mcp.token"),
		shaCache:           make(map[string]shaCacheEntry),
		prefs:              PrefsState{Revision: 0, Items: make(map[string]string)},
		mcpReadyCh:         make(chan struct{}),
		stopCh:             make(chan struct{}),
		supervisorDone:     make(chan struct{}),
		liveSupervisorDone: make(chan struct{}),
		mcpTransport: &http.Transport{
			Proxy:                 nil,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}

	if verBytes, err := os.ReadFile(filepath.Join(cfg.SiteDir, "upstream-version.txt")); err == nil {
		s.upstreamVersion = strings.TrimSpace(string(verBytes))
	}
	if syncVerBytes, err := os.ReadFile(filepath.Join(cfg.SiteDir, "sync-version.txt")); err == nil {
		s.syncVersion = strings.TrimSpace(string(syncVerBytes))
	}
	if buildBytes, err := os.ReadFile(filepath.Join(cfg.SiteDir, "build.json")); err == nil {
		var buildMeta struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(buildBytes, &buildMeta) == nil {
			s.appVersion = strings.TrimSpace(buildMeta.Version)
		}
	}

	if err := s.loadPrefs(); err != nil {
		return nil, fmt.Errorf("loading prefs: %w", err)
	}

	if !cfg.MCPEnabled {
		close(s.supervisorDone)
		close(s.liveSupervisorDone)
		s.startWarmShaCache()
		return s, nil
	}

	if err := s.resolveOrCreateMCPToken(); err != nil {
		return nil, err
	}

	if cfg.MCPBackendURL != "" {
		u, err := url.Parse(cfg.MCPBackendURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid MCPBackendURL %q", cfg.MCPBackendURL)
		}
		s.mcpRenderGPU = cfg.MCPRenderGPU == "true"
		s.setMCPBackend(u, s.mcpRenderGPU, true)
		close(s.supervisorDone)
		close(s.liveSupervisorDone)
		s.startWarmShaCache()
		return s, nil
	}

	cliPath, err := resolveExecutable(cfg.CLIBin)
	if err != nil {
		return nil, fmt.Errorf("MCP CLI binary %q unavailable: %w", cfg.CLIBin, err)
	}
	s.cfg.CLIBin = cliPath

	if err := os.MkdirAll(mcpHomeDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", mcpHomeDir, err)
	}
	if err := os.MkdirAll(mcpCacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", mcpCacheDir, err)
	}
	if err := os.MkdirAll(mcpRuntimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating %s: %w", mcpRuntimeDir, err)
	}
	if err := os.Chmod(mcpRuntimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", mcpRuntimeDir, err)
	}

	s.gpuStatus = probeGPUStatus(cliPath)
	useRenderGPU := false
	switch s.cfg.MCPRenderGPU {
	case "true":
		useRenderGPU = true
	case "false":
		useRenderGPU = false
	case "auto":
		useRenderGPU = probeHardwareGPU(cliPath)
	}
	s.setMCPBackend(nil, useRenderGPU, false)

	if !cfg.DisableMCPLiveBridge && !cfg.MCPSessionDesigns {
		cb, err := NewControlBridge(s.designsDir, cliPath, s.saveDesignBytesInternal)
		if err != nil {
			return nil, err
		}
		s.controlBridge = cb
		s.mcpRouter = newMCPSessionRouter(s.mcpToken, s.mcpTransport)
		go s.superviseLiveMCP()
	} else {
		close(s.liveSupervisorDone)
	}

	go s.superviseMCP(useRenderGPU)
	s.startWarmShaCache()
	return s, nil
}

func (s *Server) loadPrefs() error {
	data, err := os.ReadFile(s.prefsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var loaded PrefsState
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("parsing %s: %w", s.prefsPath, err)
	}
	filtered := make(map[string]string)
	for k, v := range loaded.Items {
		if allowedPrefKeys[k] {
			filtered[k] = v
		}
	}
	s.prefs = PrefsState{
		Revision: loaded.Revision,
		Items:    filtered,
	}
	return nil
}

var (
	errSymlinkOrNonRegular = errors.New("symlink or non-regular path not allowed")
	errParentNotDir        = errors.New("parent path is not a directory")
)

func ValidateFileSegment(name string) error {
	if name == "" || len(name) > 255 {
		return errors.New("file name must be 1..255 bytes")
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return errors.New("invalid or hidden file name")
	}
	if strings.ContainsAny(name, `/\`) {
		return errors.New("file name must not contain slashes")
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return errors.New("file name contains control characters")
		}
	}
	lower := strings.ToLower(name)
	if reservedFiles[lower] || strings.HasPrefix(lower, "keep-") ||
		strings.HasSuffix(lower, ".crswap") || strings.HasSuffix(lower, ".tmp") ||
		strings.HasSuffix(lower, ".bak") || strings.HasSuffix(lower, ".base.sc") {
		return errors.New("file name is reserved by SolidCraft")
	}
	return nil
}

func ValidateDesignName(name string) error {
	return ValidateFileSegment(name)
}

func ValidateDirSegment(name string) error {
	if name == "" || len(name) > 255 {
		return errors.New("folder name must be 1..255 bytes")
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return errors.New("invalid or hidden folder name")
	}
	if strings.ContainsAny(name, `/\`) {
		return errors.New("folder name must not contain slashes")
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return errors.New("folder name contains control characters")
		}
	}
	lower := strings.ToLower(name)
	if reservedDirs[lower] || strings.HasPrefix(lower, "channel-") {
		return errors.New("folder name is reserved by SolidCraft")
	}
	return nil
}

func ValidateDirPath(relDir string) error {
	if relDir == "" || len(relDir) > maxPathBytes {
		return errors.New("folder path must be 1..1024 bytes")
	}
	if strings.Contains(relDir, `\`) || strings.HasPrefix(relDir, "/") || strings.HasSuffix(relDir, "/") {
		return errors.New("invalid folder path")
	}
	segs := strings.Split(relDir, "/")
	if len(segs) == 0 || len(segs) > maxDirSegments {
		return errors.New("folder depth exceeds limit")
	}
	for _, seg := range segs {
		if err := ValidateDirSegment(seg); err != nil {
			return err
		}
	}
	return nil
}

func ValidateDesignPath(relPath string) error {
	if relPath == "" || len(relPath) > maxPathBytes {
		return errors.New("design path must be 1..1024 bytes")
	}
	if strings.Contains(relPath, `\`) || strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return errors.New("invalid design path")
	}
	segs := strings.Split(relPath, "/")
	if len(segs) == 0 || len(segs) > maxPathSegments {
		return errors.New("design path depth exceeds limit")
	}
	for i := 0; i < len(segs)-1; i++ {
		if err := ValidateDirSegment(segs[i]); err != nil {
			return err
		}
	}
	return ValidateFileSegment(segs[len(segs)-1])
}

func ValidateBackupFileName(name string) error {
	if name == "" || len(name) > 255 || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return errors.New("invalid backup file name")
	}
	if strings.ContainsAny(name, `/\`) {
		return errors.New("backup file name must not contain slashes")
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return errors.New("backup file name contains control characters")
		}
	}
	return nil
}

// extractRelDesignPath decodes multi-segment relative paths under prefix while checking both raw
// escaped segments and decoded segments so encoded slashes (%2F / %5C) or traversal fail with 400.
func extractRelDesignPath(r *http.Request, prefix string) (string, error) {
	escapedPath := r.URL.EscapedPath()
	if !strings.HasPrefix(escapedPath, prefix) {
		return "", errors.New("invalid path prefix")
	}
	rawTail := strings.TrimPrefix(escapedPath, prefix)
	if rawTail == "" || strings.HasPrefix(rawTail, "/") || strings.HasSuffix(rawTail, "/") {
		return "", errors.New("invalid design path")
	}
	rawSegs := strings.Split(rawTail, "/")
	decodedSegs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg == "" {
			return "", errors.New("empty path segment")
		}
		lowerSeg := strings.ToLower(seg)
		if strings.Contains(lowerSeg, "%2f") || strings.Contains(lowerSeg, "%5c") {
			return "", errors.New("encoded slash not allowed")
		}
		dec, err := url.PathUnescape(seg)
		if err != nil {
			return "", err
		}
		if strings.ContainsAny(dec, `/\`) {
			return "", errors.New("slash not allowed in path segment")
		}
		decodedSegs = append(decodedSegs, dec)
	}
	relPath := strings.Join(decodedSegs, "/")
	if err := ValidateDesignPath(relPath); err != nil {
		return "", err
	}
	return relPath, nil
}

func resolveSafeDirPath(rootDir, relDir string, create bool) (string, error) {
	if relDir == "" {
		return rootDir, nil
	}
	if err := ValidateDirPath(relDir); err != nil {
		return "", err
	}
	cur := rootDir
	for _, seg := range strings.Split(relDir, "/") {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", errSymlinkOrNonRegular
			}
			if !info.Mode().IsDir() {
				return "", errParentNotDir
			}
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return "", os.ErrNotExist
			}
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil {
				if errors.Is(mkErr, os.ErrExist) {
					info2, err2 := os.Lstat(cur)
					if err2 != nil {
						return "", err2
					}
					if info2.Mode()&os.ModeSymlink != 0 {
						return "", errSymlinkOrNonRegular
					}
					if !info2.Mode().IsDir() {
						return "", errParentNotDir
					}
					continue
				}
				return "", mkErr
			}
			continue
		}
		return "", err
	}
	return cur, nil
}

func resolveSafeDesignPath(rootDir, relPath string, createParents bool) (string, error) {
	if err := ValidateDesignPath(relPath); err != nil {
		return "", err
	}
	parentRel := path.Dir(relPath)
	baseName := path.Base(relPath)
	parentFull := rootDir
	if parentRel != "." && parentRel != "" {
		var err error
		parentFull, err = resolveSafeDirPath(rootDir, parentRel, createParents)
		if err != nil {
			return "", err
		}
	}
	fullPath := filepath.Join(parentFull, baseName)
	info, err := os.Lstat(fullPath)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errSymlinkOrNonRegular
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return fullPath, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/mcp" || p == "/mcp/" || strings.HasPrefix(p, "/mcp/") {
		s.handleMCP(w, r)
		return
	}
	if strings.HasPrefix(p, "/api/") {
		s.handleAPI(w, r)
		return
	}
	s.handleStatic(w, r)
}

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/api/healthz":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleHealthz(w, r)

	case p == "/api/state":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleState(w, r)

	case p == "/api/prefs":
		switch r.Method {
		case http.MethodGet:
			s.handleGetPrefs(w, r)
		case http.MethodPut:
			s.handlePutPrefs(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case strings.HasPrefix(p, "/api/files/"):
		relPath, err := extractRelDesignPath(r, "/api/files/")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.handleGetFile(w, r, relPath)
		case http.MethodPut:
			s.handlePutFile(w, r, relPath)
		case http.MethodDelete:
			s.handleDeleteFile(w, r, relPath)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case p == "/api/mkdir":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleMkdir(w, r)

	case p == "/api/rename":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRenameFile(w, r)

	case p == "/api/backups" || p == "/api/backups/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleListBackups(w, r, "")

	case p == "/api/control/poll":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if s.controlBridge == nil {
			http.NotFound(w, r)
			return
		}
		s.controlBridge.HandlePoll(w, r)

	case p == "/api/control/reply":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if s.controlBridge == nil {
			http.NotFound(w, r)
			return
		}
		s.controlBridge.HandleReply(w, r)

	case p == "/api/control/disconnect":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if s.controlBridge == nil {
			http.NotFound(w, r)
			return
		}
		s.controlBridge.HandleDisconnect(w, r)

	case strings.HasPrefix(p, "/api/backups/"):
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleBackupSubpath(w, r)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	files, err := s.listFiles()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"solidcraftVersion": s.upstreamVersion,
		"appVersion":        s.appVersion,
		"syncVersion":       s.syncVersion,
		"designCount":       len(files),
		"mcp":               s.mcpHealthStatus(),
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	files, dirs, err := s.listFilesAndDirs()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.prefsMu.RLock()
	prefs := PrefsState{
		Revision: s.prefs.Revision,
		Items:    maps.Clone(s.prefs.Items),
	}
	s.prefsMu.RUnlock()

	writeJSON(w, http.StatusOK, StateResponse{
		Files:       files,
		Dirs:        dirs,
		Prefs:       prefs,
		AppVersion:  s.appVersion,
		SyncVersion: s.syncVersion,
	})
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "mkdir payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req MkdirRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid mkdir JSON", http.StatusBadRequest)
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	if err := ValidateDirPath(req.Path); err != nil {
		http.Error(w, fmt.Sprintf("invalid folder path: %v", err), http.StatusBadRequest)
		return
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	if _, err := resolveSafeDirPath(s.designsDir, req.Path, true); err != nil {
		if errors.Is(err, errParentNotDir) {
			http.Error(w, "a file with that name already exists in path", http.StatusConflict)
			return
		}
		if errors.Is(err, errSymlinkOrNonRegular) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"path": req.Path})
}

func (s *Server) listFiles() ([]FileEntry, error) {
	files, _, err := s.listFilesAndDirs()
	return files, err
}

func (s *Server) listFilesAndDirs() ([]FileEntry, []string, error) {
	files := make([]FileEntry, 0)
	dirs := make([]string, 0)

	var walk func(curFull, curRel string, segDepth int) error
	walk = func(curFull, curRel string, segDepth int) error {
		entries, err := os.ReadDir(curFull)
		if err != nil {
			return err
		}
		for _, de := range entries {
			name := de.Name()
			fullPath := filepath.Join(curFull, name)
			info, err := os.Lstat(fullPath)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					log.Printf("[files] skipping unreadable entry %q: %v", path.Join(curRel, name), err)
				}
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			relPath := name
			if curRel != "" {
				relPath = curRel + "/" + name
			}
			if info.Mode().IsDir() {
				if segDepth+1 > maxDirSegments {
					continue
				}
				if err := ValidateDirSegment(name); err != nil {
					continue
				}
				if len(relPath) > maxPathBytes {
					continue
				}
				dirs = append(dirs, relPath)
				if err := walk(fullPath, relPath, segDepth+1); err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						log.Printf("[files] skipping unreadable dir %q: %v", relPath, err)
					}
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if s.cfg.MaxFileBytes > 0 && info.Size() > s.cfg.MaxFileBytes {
				continue
			}
			if err := ValidateFileSegment(name); err != nil {
				continue
			}
			if len(relPath) > maxPathBytes {
				continue
			}
			sha, err := s.fileSha(relPath, fullPath, info)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					log.Printf("[files] skipping file %q: %v", relPath, err)
				}
				continue
			}
			files = append(files, FileEntry{
				Name:    relPath,
				Size:    info.Size(),
				Sha256:  sha,
				MtimeMs: info.ModTime().UnixMilli(),
			})
		}
		return nil
	}

	if err := walk(s.designsDir, "", 0); err != nil {
		return nil, nil, err
	}

	sort.Slice(files, func(i, j int) bool {
		li, lj := strings.ToLower(files[i].Name), strings.ToLower(files[j].Name)
		if li == lj {
			return files[i].Name < files[j].Name
		}
		return li < lj
	})
	sort.Slice(dirs, func(i, j int) bool {
		li, lj := strings.ToLower(dirs[i]), strings.ToLower(dirs[j])
		if li == lj {
			return dirs[i] < dirs[j]
		}
		return li < lj
	})
	return files, dirs, nil
}

func (s *Server) startWarmShaCache() {
	s.bgWg.Add(1)
	go s.warmShaCache()
}

func (s *Server) warmShaCache() {
	defer s.bgWg.Done()
	var walk func(curFull, curRel string, segDepth int)
	walk = func(curFull, curRel string, segDepth int) {
		entries, err := os.ReadDir(curFull)
		if err != nil {
			return
		}
		for _, de := range entries {
			select {
			case <-s.stopCh:
				return
			default:
			}
			name := de.Name()
			fullPath := filepath.Join(curFull, name)
			info, err := os.Lstat(fullPath)
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			relPath := name
			if curRel != "" {
				relPath = curRel + "/" + name
			}
			if info.Mode().IsDir() {
				if segDepth+1 > maxDirSegments || ValidateDirSegment(name) != nil || len(relPath) > maxPathBytes {
					continue
				}
				walk(fullPath, relPath, segDepth+1)
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if s.cfg.MaxFileBytes > 0 && info.Size() > s.cfg.MaxFileBytes {
				continue
			}
			if ValidateFileSegment(name) != nil || len(relPath) > maxPathBytes {
				continue
			}
			_, _ = s.fileSha(relPath, fullPath, info)
		}
	}
	walk(s.designsDir, "", 0)
}

func (s *Server) fileSha(name, fullPath string, info os.FileInfo) (string, error) {
	mtimeNano := info.ModTime().UnixNano()
	size := info.Size()

	s.shaMu.RLock()
	cached, ok := s.shaCache[name]
	s.shaMu.RUnlock()
	if ok && cached.size == size && cached.mtimeNano == mtimeNano {
		return cached.sha256, nil
	}

	f, err := os.Open(fullPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	st1, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st1.Mode().IsRegular() {
		return "", errSymlinkOrNonRegular
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sha := hex.EncodeToString(h.Sum(nil))

	st2, err := f.Stat()
	if err == nil && os.SameFile(info, st1) && st1.Mode().IsRegular() && st1.Size() == st2.Size() && st1.ModTime().Equal(st2.ModTime()) {
		s.setCachedSha(name, st1.Size(), st1.ModTime().UnixNano(), sha)
	}
	return sha, nil
}

func (s *Server) setCachedSha(name string, size, mtimeNano int64, sha string) {
	s.shaMu.Lock()
	s.shaCache[name] = shaCacheEntry{
		size:      size,
		mtimeNano: mtimeNano,
		sha256:    sha,
	}
	s.shaMu.Unlock()
}

func (s *Server) deleteCachedSha(name string) {
	s.shaMu.Lock()
	delete(s.shaCache, name)
	s.shaMu.Unlock()
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request, name string) {
	s.fileMu.RLock()
	fullPath, err := resolveSafeDesignPath(s.designsDir, name, false)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errSymlinkOrNonRegular) || errors.Is(err, errParentNotDir) {
		s.fileMu.RUnlock()
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fileMu.RUnlock()
		http.Error(w, "cannot read design", http.StatusInternalServerError)
		return
	}
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		s.fileMu.RUnlock()
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fileMu.RUnlock()
		http.Error(w, "cannot read design", http.StatusInternalServerError)
		return
	}
	sha, err := s.fileSha(name, fullPath, info)
	if err != nil {
		s.fileMu.RUnlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f, err := os.Open(fullPath)
	s.fileMu.RUnlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	etag := fmt.Sprintf(`"%s"`, sha)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")

	if ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match")); ifNoneMatch != "" {
		cleaned := strings.TrimPrefix(ifNoneMatch, "W/")
		if cleaned == etag || strings.Trim(cleaned, `"`) == sha {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	http.ServeContent(w, r, path.Base(name), info.ModTime(), f)
}

func (s *Server) handlePutFile(w http.ResponseWriter, r *http.Request, name string) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxFileBytes)

	tmpFile, err := os.CreateTemp(s.designsDir, ".tmp-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), r.Body)
	closeErr := tmpFile.Close()
	if copyErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(copyErr, &maxErr) {
			http.Error(w, "file exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, fmt.Sprintf("reading upload: %v", copyErr), http.StatusBadRequest)
		return
	}
	if closeErr != nil {
		http.Error(w, closeErr.Error(), http.StatusInternalServerError)
		return
	}
	if err := syncFilePath(tmpPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	newSha := hex.EncodeToString(hasher.Sum(nil))
	baseSha := strings.Trim(strings.TrimSpace(r.Header.Get("X-Base-SHA256")), `"`)

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	targetPath, err := resolveSafeDesignPath(s.designsDir, name, true)
	if err != nil {
		switch {
		case errors.Is(err, errSymlinkOrNonRegular):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, errParentNotDir):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	oldInfo, statErr := os.Lstat(targetPath)
	conflictCopy := ""

	if statErr == nil {
		if !oldInfo.Mode().IsRegular() {
			http.Error(w, "target path is not a regular file", http.StatusConflict)
			return
		}
		oldSha, err := s.fileSha(name, targetPath, oldInfo)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if oldSha == newSha {
			w.Header().Set("ETag", fmt.Sprintf(`"%s"`, newSha))
			writeJSON(w, http.StatusOK, PutFileResponse{
				Name:      name,
				Size:      oldInfo.Size(),
				Sha256:    newSha,
				MtimeMs:   oldInfo.ModTime().UnixMilli(),
				Unchanged: true,
			})
			return
		}

		now := time.Now().UTC()
		if s.cfg.MaxBackups > 0 {
			if err := s.createBackupLocked(name, targetPath, "save", oldSha, now); err != nil {
				http.Error(w, fmt.Sprintf("saving backup: %v", err), http.StatusInternalServerError)
				return
			}
		}

		if baseSha != "" && !strings.EqualFold(baseSha, oldSha) {
			conflictName, err := s.createConflictCopyLocked(name, targetPath, oldSha, now)
			if err != nil {
				http.Error(w, fmt.Sprintf("saving conflict copy: %v", err), http.StatusInternalServerError)
				return
			}
			conflictCopy = conflictName
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		http.Error(w, statErr.Error(), http.StatusInternalServerError)
		return
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			if copyErr := copyFileAtomic(tmpPath, targetPath); copyErr != nil {
				http.Error(w, copyErr.Error(), http.StatusInternalServerError)
				return
			}
			_ = os.Remove(tmpPath)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	cleanupTmp = false

	newInfo, err := os.Lstat(targetPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setCachedSha(name, newInfo.Size(), newInfo.ModTime().UnixNano(), newSha)

	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, newSha))
	writeJSON(w, http.StatusOK, PutFileResponse{
		Name:         name,
		Size:         written,
		Sha256:       newSha,
		MtimeMs:      newInfo.ModTime().UnixMilli(),
		ConflictCopy: conflictCopy,
	})
}

func (s *Server) saveDesignBytesInternal(relPath string, data []byte) (string, error) {
	if s.cfg.MaxFileBytes > 0 && int64(len(data)) > s.cfg.MaxFileBytes {
		return "", errors.New("file exceeds maximum allowed size")
	}

	tmpFile, err := os.CreateTemp(s.designsDir, ".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	sum := sha256.Sum256(data)
	newSha := hex.EncodeToString(sum[:])

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return "", err
	}
	if err := tmpFile.Close(); err != nil {
		return "", err
	}
	if err := syncFilePath(tmpPath); err != nil {
		return "", err
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	targetPath, err := resolveSafeDesignPath(s.designsDir, relPath, true)
	if err != nil {
		return "", err
	}

	oldInfo, statErr := os.Lstat(targetPath)
	if statErr == nil {
		if !oldInfo.Mode().IsRegular() {
			return "", errors.New("target path is not a regular file")
		}
		oldSha, err := s.fileSha(relPath, targetPath, oldInfo)
		if err != nil {
			return "", err
		}
		if oldSha == newSha {
			return newSha, nil
		}
		if s.cfg.MaxBackups > 0 {
			if err := s.createBackupLocked(relPath, targetPath, "save", oldSha, time.Now().UTC()); err != nil {
				return "", fmt.Errorf("saving backup: %w", err)
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			if copyErr := copyFileAtomic(tmpPath, targetPath); copyErr != nil {
				return "", copyErr
			}
			_ = os.Remove(tmpPath)
		} else {
			return "", err
		}
	}
	cleanupTmp = false

	newInfo, err := os.Lstat(targetPath)
	if err != nil {
		return "", err
	}
	s.setCachedSha(relPath, newInfo.Size(), newInfo.ModTime().UnixNano(), newSha)
	return newSha, nil
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request, name string) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	targetPath, err := resolveSafeDesignPath(s.designsDir, name, false)
	if errors.Is(err, os.ErrNotExist) {
		s.deleteCachedSha(name)
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": false})
		return
	}
	if errors.Is(err, errSymlinkOrNonRegular) || errors.Is(err, errParentNotDir) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	oldInfo, err := os.Lstat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		s.deleteCachedSha(name)
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": false})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !oldInfo.Mode().IsRegular() {
		http.Error(w, "target path is not a regular file", http.StatusBadRequest)
		return
	}

	if s.cfg.MaxBackups > 0 {
		oldSha, err := s.fileSha(name, targetPath, oldInfo)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := s.createBackupLocked(name, targetPath, "deleted", oldSha, time.Now().UTC()); err != nil {
			http.Error(w, fmt.Sprintf("saving delete backup: %v", err), http.StatusInternalServerError)
			return
		}
	}

	if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.deleteCachedSha(name)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleRenameFile(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "rename payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req RenameFileRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid rename JSON", http.StatusBadRequest)
		return
	}
	if err := ValidateDesignPath(req.From); err != nil {
		http.Error(w, fmt.Sprintf("invalid source name: %v", err), http.StatusBadRequest)
		return
	}
	if err := ValidateDesignPath(req.To); err != nil {
		http.Error(w, fmt.Sprintf("invalid target name: %v", err), http.StatusBadRequest)
		return
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	fromPath, err := resolveSafeDesignPath(s.designsDir, req.From, false)
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, errSymlinkOrNonRegular) || errors.Is(err, errParentNotDir) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	fromInfo, err := os.Lstat(fromPath)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !fromInfo.Mode().IsRegular()) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	fromSha, err := s.fileSha(req.From, fromPath, fromInfo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if req.From == req.To {
		writeJSON(w, http.StatusOK, RenameFileResponse{
			From:    req.From,
			To:      req.To,
			Size:    fromInfo.Size(),
			Sha256:  fromSha,
			MtimeMs: fromInfo.ModTime().UnixMilli(),
		})
		return
	}

	toPath, err := resolveSafeDesignPath(s.designsDir, req.To, true)
	if err != nil {
		switch {
		case errors.Is(err, errSymlinkOrNonRegular):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, errParentNotDir):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	toInfo, toErr := os.Lstat(toPath)
	now := time.Now().UTC()
	if toErr == nil {
		if !toInfo.Mode().IsRegular() {
			http.Error(w, "target is not a regular file", http.StatusBadRequest)
			return
		}
		if !req.Overwrite {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "a file with that name already exists"})
			return
		}
		if s.cfg.MaxBackups > 0 {
			toSha, err := s.fileSha(req.To, toPath, toInfo)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if err := s.createBackupLocked(req.To, toPath, "save", toSha, now); err != nil {
				http.Error(w, fmt.Sprintf("saving target backup: %v", err), http.StatusInternalServerError)
				return
			}
		}
	} else if !errors.Is(toErr, os.ErrNotExist) {
		http.Error(w, toErr.Error(), http.StatusInternalServerError)
		return
	}

	if s.cfg.MaxBackups > 0 {
		if err := s.createBackupLocked(req.From, fromPath, "renamed", fromSha, now); err != nil {
			http.Error(w, fmt.Sprintf("saving rename backup: %v", err), http.StatusInternalServerError)
			return
		}
	}

	if err := os.Rename(fromPath, toPath); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			if copyErr := copyFileAtomic(fromPath, toPath); copyErr != nil {
				http.Error(w, copyErr.Error(), http.StatusInternalServerError)
				return
			}
			if rmErr := os.Remove(fromPath); rmErr != nil {
				http.Error(w, rmErr.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	newInfo, err := os.Lstat(toPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.deleteCachedSha(req.From)
	s.setCachedSha(req.To, newInfo.Size(), newInfo.ModTime().UnixNano(), fromSha)

	writeJSON(w, http.StatusOK, RenameFileResponse{
		From:    req.From,
		To:      req.To,
		Size:    newInfo.Size(),
		Sha256:  fromSha,
		MtimeMs: newInfo.ModTime().UnixMilli(),
	})
}

const maxFilenameBytes = 255

func safeDesignExt(designName string) string {
	base := path.Base(designName)
	ext := filepath.Ext(base)
	if len(ext) > 32 || ext == base {
		return ""
	}
	return ext
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for len(s) > maxBytes {
		_, size := utf8.DecodeLastRuneInString(s)
		if size <= 0 {
			s = s[:len(s)-1]
		} else {
			s = s[:len(s)-size]
		}
	}
	return s
}

func resolveSafeBackupDir(backupsRoot, relDesignPath string, create bool) (string, error) {
	if err := ValidateDesignPath(relDesignPath); err != nil {
		return "", err
	}
	parentRel := path.Dir(relDesignPath)
	baseName := path.Base(relDesignPath)
	parentFull := backupsRoot
	if parentRel != "." && parentRel != "" {
		var err error
		parentFull, err = resolveSafeDirPath(backupsRoot, parentRel, create)
		if err != nil {
			return "", err
		}
	}
	dir := filepath.Join(parentFull, baseName)
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errSymlinkOrNonRegular
		}
		if !info.Mode().IsDir() {
			return "", errParentNotDir
		}
		return dir, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return "", os.ErrNotExist
		}
		if mkErr := os.Mkdir(dir, 0o755); mkErr != nil {
			if errors.Is(mkErr, os.ErrExist) {
				info2, err2 := os.Lstat(dir)
				if err2 != nil {
					return "", err2
				}
				if info2.Mode()&os.ModeSymlink != 0 {
					return "", errSymlinkOrNonRegular
				}
				if !info2.Mode().IsDir() {
					return "", errParentNotDir
				}
				return dir, nil
			}
			return "", mkErr
		}
		return dir, nil
	}
	return "", err
}

func (s *Server) createBackupLocked(designName, srcPath, reason, oldSha string, now time.Time) error {
	dir, err := resolveSafeBackupDir(s.backupsDir, designName, true)
	if err != nil {
		return err
	}

	ext := safeDesignExt(designName)
	sha8 := oldSha
	if len(sha8) > 8 {
		sha8 = sha8[:8]
	}
	stamp := now.Format("20060102T150405.000Z")

	var dstPath string
	for seq := 0; seq < 10000; seq++ {
		var candidate string
		if seq == 0 {
			candidate = fmt.Sprintf("%s_%s_%s%s", stamp, reason, sha8, ext)
		} else {
			candidate = fmt.Sprintf("%s_%02d_%s_%s%s", stamp, seq, reason, sha8, ext)
		}
		p := filepath.Join(dir, candidate)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			dstPath = p
			break
		} else if err != nil {
			return err
		}
	}
	if dstPath == "" {
		return errors.New("exhausted unique backup file names")
	}

	if err := copyFileAtomic(srcPath, dstPath); err != nil {
		return err
	}
	return pruneBackupsDir(dir, s.cfg.MaxBackups)
}

func pruneBackupsDir(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type item struct {
		name string
		info os.FileInfo
	}
	var items []item
	for _, de := range entries {
		if de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		items = append(items, item{name: de.Name(), info: info})
	}
	if len(items) <= keep {
		return nil
	}
	// Sort oldest first; tie-break by filename so timestamp+seq order is strictly preserved.
	sort.Slice(items, func(i, j int) bool {
		if items[i].info.ModTime().Equal(items[j].info.ModTime()) {
			return items[i].name < items[j].name
		}
		return items[i].info.ModTime().Before(items[j].info.ModTime())
	})
	for i := 0; i < len(items)-keep; i++ {
		_ = os.Remove(filepath.Join(dir, items[i].name))
	}
	return nil
}

func (s *Server) createConflictCopyLocked(designName, srcPath, oldSha string, now time.Time) (string, error) {
	parentDir := path.Dir(designName)
	baseName := path.Base(designName)
	ext := safeDesignExt(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	stamp := now.Format("2006-01-02 15-04-05")

	maxBaseBytes := maxFilenameBytes
	if parentDir != "." && parentDir != "" {
		if avail := maxPathBytes - len(parentDir) - 1; avail < maxBaseBytes {
			maxBaseBytes = avail
		}
	}

	dstDir := filepath.Dir(srcPath)
	for seq := 1; seq < 10000; seq++ {
		var suffix string
		if seq == 1 {
			suffix = fmt.Sprintf(" (conflict %s)%s", stamp, ext)
		} else {
			suffix = fmt.Sprintf(" (conflict %s %d)%s", stamp, seq, ext)
		}
		maxStem := maxBaseBytes - len(suffix)
		if maxStem < 1 {
			return "", errors.New("conflict filename suffix exceeds limit")
		}
		baseCandidate := truncateUTF8Bytes(stem, maxStem) + suffix
		candidateRel := baseCandidate
		if parentDir != "." && parentDir != "" {
			candidateRel = parentDir + "/" + baseCandidate
		}
		dstPath := filepath.Join(dstDir, baseCandidate)
		if _, err := os.Lstat(dstPath); errors.Is(err, os.ErrNotExist) {
			if err := copyFileAtomic(srcPath, dstPath); err != nil {
				return "", err
			}
			if info, err := os.Lstat(dstPath); err == nil {
				s.setCachedSha(candidateRel, info.Size(), info.ModTime().UnixNano(), oldSha)
			}
			return candidateRel, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("exhausted unique conflict copy names")
}

func (s *Server) handleBackupSubpath(w http.ResponseWriter, r *http.Request) {
	escapedPath := r.URL.EscapedPath()
	rawTail := strings.TrimPrefix(escapedPath, "/api/backups/")
	if rawTail == "" {
		s.handleListBackups(w, r, "")
		return
	}
	isDirListSuffix := strings.HasSuffix(rawTail, "/")
	if isDirListSuffix {
		rawTail = strings.TrimSuffix(rawTail, "/")
	}
	if rawTail == "" || strings.HasPrefix(rawTail, "/") {
		http.Error(w, "invalid backup path", http.StatusBadRequest)
		return
	}
	rawSegs := strings.Split(rawTail, "/")
	segs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg == "" {
			http.Error(w, "empty path segment", http.StatusBadRequest)
			return
		}
		lower := strings.ToLower(seg)
		if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			http.Error(w, "encoded slash not allowed", http.StatusBadRequest)
			return
		}
		dec, err := url.PathUnescape(seg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.ContainsAny(dec, `/\`) {
			http.Error(w, "slash not allowed in path segment", http.StatusBadRequest)
			return
		}
		segs = append(segs, dec)
	}

	fullCandidate := strings.Join(segs, "/")
	if isDirListSuffix || len(segs) == 1 {
		if err := ValidateDesignPath(fullCandidate); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.handleListBackups(w, r, fullCandidate)
		return
	}

	parentDesign := strings.Join(segs[:len(segs)-1], "/")
	lastSeg := segs[len(segs)-1]

	isBackupFile := false
	if ValidateDesignPath(parentDesign) == nil && ValidateBackupFileName(lastSeg) == nil {
		if backupSnapshotRe.MatchString(lastSeg) {
			isBackupFile = true
		} else if fullErr := ValidateDesignPath(fullCandidate); fullErr == nil {
			s.fileMu.RLock()
			if bp, err := resolveSafeBackupDir(s.backupsDir, parentDesign, false); err == nil {
				if info, lErr := os.Lstat(filepath.Join(bp, lastSeg)); lErr == nil && info.Mode().IsRegular() {
					isBackupFile = true
				}
			}
			s.fileMu.RUnlock()
		} else {
			http.Error(w, fullErr.Error(), http.StatusBadRequest)
			return
		}
	}

	if !isBackupFile {
		if err := ValidateDesignPath(fullCandidate); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.handleListBackups(w, r, fullCandidate)
		return
	}

	if err := ValidateDesignPath(parentDesign); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := ValidateBackupFileName(lastSeg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.fileMu.RLock()
	designBackupDir, err := resolveSafeBackupDir(s.backupsDir, parentDesign, false)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errSymlinkOrNonRegular) || errors.Is(err, errParentNotDir) {
		s.fileMu.RUnlock()
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fileMu.RUnlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fullPath := filepath.Join(designBackupDir, lastSeg)
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		s.fileMu.RUnlock()
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fileMu.RUnlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f, err := os.Open(fullPath)
	s.fileMu.RUnlock()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": lastSeg}))
	http.ServeContent(w, r, lastSeg, info.ModTime(), f)
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request, filterDesign string) {
	s.fileMu.RLock()
	defer s.fileMu.RUnlock()

	backups := make([]BackupEntry, 0)
	if filterDesign != "" {
		dirPath, err := resolveSafeBackupDir(s.backupsDir, filterDesign, false)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, errSymlinkOrNonRegular) || errors.Is(err, errParentNotDir) {
			writeJSON(w, http.StatusOK, map[string]any{"backups": backups})
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		entries, err := os.ReadDir(dirPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), ".") {
				continue
			}
			info, err := os.Lstat(filepath.Join(dirPath, de.Name()))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			backups = append(backups, BackupEntry{
				Design:     filterDesign,
				BackupFile: de.Name(),
				Size:       info.Size(),
				MtimeMs:    info.ModTime().UnixMilli(),
			})
		}
	} else {
		var walkBackups func(curFull, curRel string, segDepth int) error
		walkBackups = func(curFull, curRel string, segDepth int) error {
			entries, err := os.ReadDir(curFull)
			if err != nil {
				return err
			}
			for _, de := range entries {
				name := de.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				fullPath := filepath.Join(curFull, name)
				info, err := os.Lstat(fullPath)
				if err != nil || info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if info.Mode().IsDir() {
					if segDepth+1 > maxPathSegments {
						continue
					}
					nextRel := name
					if curRel != "" {
						nextRel = curRel + "/" + name
					}
					if len(nextRel) > maxPathBytes {
						continue
					}
					if err := walkBackups(fullPath, nextRel, segDepth+1); err != nil && !errors.Is(err, os.ErrNotExist) {
						log.Printf("[backups] skipping unreadable dir %q: %v", nextRel, err)
					}
					continue
				}
				if !info.Mode().IsRegular() || curRel == "" {
					continue
				}
				if ValidateDesignPath(curRel) != nil || ValidateBackupFileName(name) != nil {
					continue
				}
				backups = append(backups, BackupEntry{
					Design:     curRel,
					BackupFile: name,
					Size:       info.Size(),
					MtimeMs:    info.ModTime().UnixMilli(),
				})
			}
			return nil
		}
		if err := walkBackups(s.backupsDir, "", 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	sort.Slice(backups, func(i, j int) bool {
		if backups[i].MtimeMs == backups[j].MtimeMs {
			if backups[i].Design == backups[j].Design {
				return backups[i].BackupFile > backups[j].BackupFile
			}
			return backups[i].Design < backups[j].Design
		}
		return backups[i].MtimeMs > backups[j].MtimeMs
	})

	writeJSON(w, http.StatusOK, map[string]any{"backups": backups})
}

func (s *Server) handleGetPrefs(w http.ResponseWriter, r *http.Request) {
	s.prefsMu.RLock()
	out := PrefsState{
		Revision: s.prefs.Revision,
		Items:    maps.Clone(s.prefs.Items),
	}
	s.prefsMu.RUnlock()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePutPrefs(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPrefsBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "preferences payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req struct {
		Items map[string]string `json:"items"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid preferences JSON", http.StatusBadRequest)
		return
	}
	if req.Items == nil {
		http.Error(w, "missing items object", http.StatusBadRequest)
		return
	}

	filtered := make(map[string]string)
	for k, v := range req.Items {
		if allowedPrefKeys[k] {
			filtered[k] = v
		}
	}

	s.prefsMu.Lock()
	defer s.prefsMu.Unlock()

	if !maps.Equal(s.prefs.Items, filtered) {
		next := PrefsState{
			Revision: s.prefs.Revision + 1,
			Items:    filtered,
		}
		if err := s.savePrefsAtomicLocked(next); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.prefs = next
	}

	writeJSON(w, http.StatusOK, PrefsState{
		Revision: s.prefs.Revision,
		Items:    maps.Clone(s.prefs.Items),
	})
}

func (s *Server) savePrefsAtomicLocked(prefs PrefsState) error {
	raw, err := json.MarshalIndent(prefs, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(s.cfg.DataDir, ".prefs-*.tmp")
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

	if _, err := tmp.Write(raw); err != nil {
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
	if err := os.Rename(tmpPath, s.prefsPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	cleanURLPath := path.Clean("/" + r.URL.Path)
	if cleanURLPath == "/" {
		cleanURLPath = "/index.html"
	}
	relPath := strings.TrimPrefix(cleanURLPath, "/")

	siteRoot, err := filepath.Abs(s.cfg.SiteDir)
	if err != nil {
		http.Error(w, "invalid site dir", http.StatusInternalServerError)
		return
	}
	target := filepath.Join(siteRoot, filepath.FromSlash(relPath))
	if target != siteRoot && !strings.HasPrefix(target, siteRoot+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}

	info, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) || (err == nil && info.IsDir()) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	f, err := os.Open(target)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	ctype := staticContentType(relPath)
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	isWasm := strings.HasSuffix(strings.ToLower(relPath), ".wasm")
	compressible := info.Size() >= gzipMinBytes && isCompressibleContentType(ctype)
	if compressible {
		w.Header().Set("Vary", "Accept-Encoding")
	}

	if isWasm {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		if immutableAssetRe.MatchString(relPath) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		etag := fmt.Sprintf(`W/"%x-%x"`, info.Size(), info.ModTime().UnixNano())
		w.Header().Set("ETag", etag)
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	if r.Method == http.MethodGet &&
		r.Header.Get("Range") == "" &&
		compressible &&
		acceptsGzip(r.Header.Get("Accept-Encoding")) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			gz = gzip.NewWriter(w)
		}
		defer gz.Close()
		_, _ = io.Copy(gz, f)
		return
	}

	http.ServeContent(w, r, filepath.Base(target), info.ModTime(), f)
}

func etagMatches(ifNoneMatch, etag string) bool {
	inm := strings.TrimSpace(ifNoneMatch)
	if inm == "" || etag == "" {
		return false
	}
	if inm == "*" {
		return true
	}
	wantOpaque := strings.TrimPrefix(etag, "W/")
	for _, raw := range strings.Split(inm, ",") {
		cand := strings.TrimSpace(raw)
		if cand == "" {
			continue
		}
		if cand == "*" || strings.TrimPrefix(cand, "W/") == wantOpaque {
			return true
		}
	}
	return false
}

func staticContentType(relPath string) string {
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".json":
		return "application/json; charset=utf-8"
	case ".webmanifest":
		return "application/manifest+json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".txt":
		return "text/plain; charset=utf-8"
	default:
		return mime.TypeByExtension(filepath.Ext(relPath))
	}
}

func isCompressibleContentType(ctype string) bool {
	base := strings.TrimSpace(strings.Split(ctype, ";")[0])
	switch base {
	case "application/wasm", "application/javascript", "text/css", "application/json",
		"application/manifest+json", "image/svg+xml", "font/ttf", "font/otf",
		"text/html", "text/plain":
		return true
	default:
		return false
	}
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		if len(fields) == 0 {
			continue
		}
		coding := strings.ToLower(strings.TrimSpace(fields[0]))
		if coding != "gzip" {
			continue
		}
		qAllowed := true
		for _, param := range fields[1:] {
			k, v, ok := strings.Cut(param, "=")
			if !ok {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err == nil && q <= 0 {
					qAllowed = false
				}
			}
		}
		if qAllowed {
			return true
		}
	}
	return false
}

func computeFileSha256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFileAtomic(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, ".copy-*")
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

	if _, err := io.Copy(tmp, src); err != nil {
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
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func syncFilePath(p string) error {
	f, err := os.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func (s *Server) mcpHealthStatus() MCPHealthStatus {
	s.mcpMu.RLock()
	ready := s.mcpReady
	liveReady := s.mcpLiveReady
	renderGPU := s.mcpRenderGPU
	s.mcpMu.RUnlock()

	liveClients := 0
	if s.controlBridge != nil {
		liveClients = s.controlBridge.LiveClientCount()
	}

	mode := ""
	if s.cfg.MCPEnabled {
		if s.controlBridge != nil && liveReady && liveClients > 0 {
			mode = "live-browser"
		} else if ready {
			mode = "headless"
		}
	}

	return MCPHealthStatus{
		Enabled:     s.cfg.MCPEnabled,
		Ready:       ready || (liveReady && liveClients > 0),
		RenderGPU:   renderGPU,
		Mode:        mode,
		LiveClients: liveClients,
		GPU:         s.gpuStatus,
	}
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.stopCh)
		s.mcpMu.Lock()
		s.mcpClosed = true
		if !s.mcpReady {
			close(s.mcpReadyCh)
			s.mcpReady = false
		}
		s.mcpReady = false
		s.mcpTargetURL = nil
		s.mcpLiveReady = false
		s.mcpLiveTargetURL = nil
		s.mcpMu.Unlock()
		if s.controlBridge != nil {
			s.controlBridge.Close()
		}
	})
	<-s.supervisorDone
	<-s.liveSupervisorDone
	s.bgWg.Wait()
	if s.mcpTransport != nil {
		s.mcpTransport.CloseIdleConnections()
	}
}

func (s *Server) setMCPBackend(target *url.URL, renderGPU bool, ready bool) {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	if s.mcpClosed {
		return
	}
	s.mcpTargetURL = target
	s.mcpRenderGPU = renderGPU
	if ready && !s.mcpReady {
		close(s.mcpReadyCh)
	} else if !ready && s.mcpReady {
		s.mcpReadyCh = make(chan struct{})
	}
	s.mcpReady = ready
}

func (s *Server) setLiveMCPBackend(target *url.URL, ready bool) {
	s.mcpMu.Lock()
	defer s.mcpMu.Unlock()
	if s.mcpClosed {
		return
	}
	s.mcpLiveTargetURL = target
	s.mcpLiveReady = ready
}

func (s *Server) getMCPTargets() (headlessURL *url.URL, headlessReady bool, liveURL *url.URL, liveReady bool) {
	s.mcpMu.RLock()
	defer s.mcpMu.RUnlock()
	return s.mcpTargetURL, s.mcpReady, s.mcpLiveTargetURL, s.mcpLiveReady
}

func (s *Server) isLiveMCPReady() bool {
	s.mcpMu.RLock()
	defer s.mcpMu.RUnlock()
	return s.mcpLiveReady && s.mcpLiveTargetURL != nil
}

func (s *Server) waitForMCPTarget(ctx context.Context, timeout time.Duration) (*url.URL, bool) {
	deadline := time.Now().Add(timeout)
	for {
		s.mcpMu.RLock()
		closed := s.mcpClosed
		ready := s.mcpReady
		target := s.mcpTargetURL
		ch := s.mcpReadyCh
		s.mcpMu.RUnlock()

		if closed {
			return nil, false
		}
		if ready && target != nil {
			return target, true
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, false
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-s.stopCh:
			timer.Stop()
			return nil, false
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return nil, false
		}
	}
}

func validateMCPToken(tok string) error {
	if len(tok) < minMCPTokenLen {
		return fmt.Errorf("MCP token must be at least %d characters", minMCPTokenLen)
	}
	for i := 0; i < len(tok); i++ {
		b := tok[i]
		if b < 0x21 || b > 0x7e {
			return errors.New("MCP token must contain only printable ASCII characters without whitespace")
		}
	}
	return nil
}

func (s *Server) resolveOrCreateMCPToken() error {
	if s.cfg.MCPToken != "" {
		if err := validateMCPToken(s.cfg.MCPToken); err != nil {
			return fmt.Errorf("invalid SOLIDCRAFT_MCP_TOKEN: %w", err)
		}
		s.mcpToken = s.cfg.MCPToken
		s.mcpTokenSource = "SOLIDCRAFT_MCP_TOKEN"
		return nil
	}

	raw, err := os.ReadFile(s.mcpTokenPath)
	if err == nil {
		tok := strings.TrimSpace(string(raw))
		if err := validateMCPToken(tok); err != nil {
			return fmt.Errorf("invalid token in %s: %w", s.mcpTokenPath, err)
		}
		s.mcpToken = tok
		s.mcpTokenSource = s.mcpTokenPath
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", s.mcpTokenPath, err)
	}

	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Errorf("generating random MCP token: %w", err)
	}
	tok := hex.EncodeToString(buf[:])
	if err := writeSecretFileAtomic(s.mcpTokenPath, []byte(tok+"\n")); err != nil {
		return fmt.Errorf("writing %s: %w", s.mcpTokenPath, err)
	}
	s.mcpToken = tok
	s.mcpTokenSource = s.mcpTokenPath
	log.Printf("generated MCP bearer token at %s", s.mcpTokenPath)
	return nil
}

func writeSecretFileAtomic(targetPath string, content []byte) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".mcp.token-*.tmp")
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

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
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
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func resolveExecutable(bin string) (string, error) {
	if strings.ContainsRune(bin, os.PathSeparator) {
		info, err := os.Stat(bin)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			return "", errors.New("path is a directory")
		}
		if info.Mode().Perm()&0o111 == 0 {
			return "", errors.New("file is not executable")
		}
		return filepath.Abs(bin)
	}
	return exec.LookPath(bin)
}

func upsertEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func probeGPUStatus(cliPath string) *GPUStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, cliPath, "gpu")
	cmd.Env = upsertEnv(os.Environ(), map[string]string{
		"HOME":            mcpHomeDir,
		"XDG_CACHE_HOME":  mcpCacheDir,
		"XDG_RUNTIME_DIR": mcpRuntimeDir,
	})
	var stdout, stderr bytesOutBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	var parsed struct {
		Policy   string `json:"policy"`
		LandsOn  string `json:"lands_on"`
		Renderer string `json:"renderer"`
		Chosen   any    `json:"chosen"`
	}
	if jErr := json.Unmarshal(stdout.Bytes(), &parsed); jErr == nil && parsed.LandsOn != "" {
		return &GPUStatus{
			Policy:   parsed.Policy,
			LandsOn:  parsed.LandsOn,
			Renderer: parsed.Renderer,
			Chosen:   parsed.Chosen,
		}
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return &GPUStatus{Error: msg}
	}
	return &GPUStatus{Error: "unexpected solidcraft-cli gpu output"}
}

type bytesOutBuffer struct {
	b []byte
}

func (b *bytesOutBuffer) Write(p []byte) (int, error) {
	if len(b.b) < 256*1024 {
		remain := 256*1024 - len(b.b)
		if len(p) > remain {
			b.b = append(b.b, p[:remain]...)
		} else {
			b.b = append(b.b, p...)
		}
	}
	return len(p), nil
}

func (b *bytesOutBuffer) Bytes() []byte {
	return b.b
}

func (b *bytesOutBuffer) String() string {
	return string(b.b)
}

func probeHardwareGPU(cliPath string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, cliPath, "gpu", "--policy", "hardware")
	cmd.Env = upsertEnv(os.Environ(), map[string]string{
		"HOME":            mcpHomeDir,
		"XDG_CACHE_HOME":  mcpCacheDir,
		"XDG_RUNTIME_DIR": mcpRuntimeDir,
	})
	return cmd.Run() == nil
}

func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected non-TCP listener address")
	}
	return addr.Port, nil
}

func scrubSecret(line, secret string) string {
	if secret == "" {
		return line
	}
	return strings.ReplaceAll(line, secret, "[REDACTED]")
}

func (s *Server) pipeProcessLogs(prefix string, r io.ReadCloser, wg *sync.WaitGroup) {
	defer wg.Done()
	defer r.Close()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	for scanner.Scan() {
		log.Printf("%s %s", prefix, scrubSecret(scanner.Text(), s.mcpToken))
	}
}

func terminateProcess(cmd *exec.Cmd, waitCh <-chan error) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-waitCh:
	case <-time.After(4 * time.Second):
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waitCh
	}
}

func (s *Server) superviseMCP(initialRenderGPU bool) {
	defer close(s.supervisorDone)

	useRenderGPU := initialRenderGPU
	backoff := 500 * time.Millisecond

	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		port, err := allocateLoopbackPort()
		if err != nil {
			log.Printf("[solidcraft-mcp] failed allocating loopback port: %v", err)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		addr := fmt.Sprintf("127.0.0.1:%d", port)
		targetURL := &url.URL{Scheme: "http", Host: addr}

		args := []string{
			"mcp",
			"--headless",
			"--allow-path", s.designsDir,
			"--require-allow-path",
			"--http", addr,
		}
		if useRenderGPU {
			args = append(args, "--render-gpu")
		}
		if s.cfg.MCPSessionDesigns {
			args = append(args, "--http-session-designs")
		}
		if s.cfg.MCPCompact {
			args = append(args, "--compact")
		}

		cmd := exec.Command(s.cfg.CLIBin, args...)
		cmd.Dir = s.designsDir
		envOverrides := map[string]string{
			"SOLIDCRAFT_MCP_TOKEN": s.mcpToken,
			"HOME":                 mcpHomeDir,
			"XDG_CACHE_HOME":       mcpCacheDir,
			"XDG_RUNTIME_DIR":      mcpRuntimeDir,
		}
		if s.controlBridge != nil {
			envOverrides["TMPDIR"] = s.controlBridge.ScratchDir()
		}
		cmd.Env = upsertEnv(os.Environ(), envOverrides)

		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			log.Printf("[solidcraft-mcp] stdout pipe error: %v", err)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			log.Printf("[solidcraft-mcp] stderr pipe error: %v", err)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		if err := cmd.Start(); err != nil {
			log.Printf("[solidcraft-mcp] failed to start %s: %v", s.cfg.CLIBin, err)
			s.setMCPBackend(nil, useRenderGPU, false)
			if s.cfg.MCPRenderGPU == "auto" && useRenderGPU {
				log.Printf("[solidcraft-mcp] retrying without --render-gpu (CPU fallback)")
				useRenderGPU = false
				continue
			}
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		var pipeWG sync.WaitGroup
		pipeWG.Add(2)
		go s.pipeProcessLogs("[solidcraft-mcp]", stdoutPipe, &pipeWG)
		go s.pipeProcessLogs("[solidcraft-mcp]", stderrPipe, &pipeWG)

		waitCh := make(chan error, 1)
		go func() {
			pipeWG.Wait()
			waitCh <- cmd.Wait()
		}()

		becameReady := false
		earlyExit := false
		var exitErr error

		for !becameReady {
			select {
			case <-s.stopCh:
				terminateProcess(cmd, waitCh)
				s.setMCPBackend(nil, useRenderGPU, false)
				return
			case exitErr = <-waitCh:
				earlyExit = true
			default:
			}
			if earlyExit {
				break
			}

			conn, dialErr := net.DialTimeout("tcp", addr, 150*time.Millisecond)
			if dialErr == nil {
				_ = conn.Close()
				becameReady = true
				backoff = 500 * time.Millisecond
				s.setMCPBackend(targetURL, useRenderGPU, true)
				log.Printf("[solidcraft-mcp] ready on http://%s/mcp (designs=%s render_gpu=%v)", addr, s.designsDir, useRenderGPU)
				break
			}

			if !s.sleepOrStop(50 * time.Millisecond) {
				terminateProcess(cmd, waitCh)
				s.setMCPBackend(nil, useRenderGPU, false)
				return
			}
		}

		if earlyExit {
			s.setMCPBackend(nil, useRenderGPU, false)
			if s.cfg.MCPRenderGPU == "auto" && useRenderGPU {
				log.Printf("[solidcraft-mcp] exited before readiness with --render-gpu (%v); falling back to CPU rendering", exitErr)
				useRenderGPU = false
				continue
			}
			log.Printf("[solidcraft-mcp] exited before readiness (%v); restarting in %s", exitErr, backoff)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		select {
		case <-s.stopCh:
			terminateProcess(cmd, waitCh)
			s.setMCPBackend(nil, useRenderGPU, false)
			return
		case exitErr = <-waitCh:
			s.setMCPBackend(nil, useRenderGPU, false)
			log.Printf("[solidcraft-mcp] exited unexpectedly (%v); restarting in %s", exitErr, backoff)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
		}
	}
}

func (s *Server) superviseLiveMCP() {
	defer close(s.liveSupervisorDone)

	backoff := 500 * time.Millisecond
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		port, err := allocateLoopbackPort()
		if err != nil {
			log.Printf("[solidcraft-mcp-live] failed allocating loopback port: %v", err)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		addr := fmt.Sprintf("127.0.0.1:%d", port)
		targetURL := &url.URL{Scheme: "http", Host: addr}

		args := []string{
			"mcp",
			"--connect", s.controlBridge.Addr(),
			"--token", s.controlBridge.Token(),
			"--allow-path", s.designsDir,
			"--require-allow-path",
			"--http", addr,
		}
		if s.cfg.MCPCompact {
			args = append(args, "--compact")
		}

		cmd := exec.Command(s.cfg.CLIBin, args...)
		cmd.Dir = s.designsDir
		cmd.Env = upsertEnv(os.Environ(), map[string]string{
			"SOLIDCRAFT_MCP_TOKEN": s.mcpToken,
			"HOME":                 mcpHomeDir,
			"XDG_CACHE_HOME":       mcpCacheDir,
			"XDG_RUNTIME_DIR":      mcpRuntimeDir,
			"TMPDIR":               s.controlBridge.ScratchDir(),
		})

		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			log.Printf("[solidcraft-mcp-live] stdout pipe error: %v", err)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			log.Printf("[solidcraft-mcp-live] stderr pipe error: %v", err)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		if err := cmd.Start(); err != nil {
			log.Printf("[solidcraft-mcp-live] failed to start %s: %v", s.cfg.CLIBin, err)
			s.setLiveMCPBackend(nil, false)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		var pipeWG sync.WaitGroup
		pipeWG.Add(2)
		go s.pipeProcessLogs("[solidcraft-mcp-live]", stdoutPipe, &pipeWG)
		go s.pipeProcessLogs("[solidcraft-mcp-live]", stderrPipe, &pipeWG)

		waitCh := make(chan error, 1)
		go func() {
			pipeWG.Wait()
			waitCh <- cmd.Wait()
		}()

		becameReady := false
		earlyExit := false
		var exitErr error

		for !becameReady {
			select {
			case <-s.stopCh:
				terminateProcess(cmd, waitCh)
				s.setLiveMCPBackend(nil, false)
				return
			case exitErr = <-waitCh:
				earlyExit = true
			default:
			}
			if earlyExit {
				break
			}

			conn, dialErr := net.DialTimeout("tcp", addr, 150*time.Millisecond)
			if dialErr == nil {
				_ = conn.Close()
				becameReady = true
				backoff = 500 * time.Millisecond
				s.setLiveMCPBackend(targetURL, true)
				log.Printf("[solidcraft-mcp-live] ready on http://%s/mcp (control=%s designs=%s)", addr, s.controlBridge.Addr(), s.designsDir)
				break
			}

			if !s.sleepOrStop(50 * time.Millisecond) {
				terminateProcess(cmd, waitCh)
				s.setLiveMCPBackend(nil, false)
				return
			}
		}

		if earlyExit {
			s.setLiveMCPBackend(nil, false)
			log.Printf("[solidcraft-mcp-live] exited before readiness (%v); restarting in %s", exitErr, backoff)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		select {
		case <-s.stopCh:
			terminateProcess(cmd, waitCh)
			s.setLiveMCPBackend(nil, false)
			return
		case exitErr = <-waitCh:
			s.setLiveMCPBackend(nil, false)
			log.Printf("[solidcraft-mcp-live] exited unexpectedly (%v); restarting in %s", exitErr, backoff)
			if !s.sleepOrStop(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
		}
	}
}

func (s *Server) sleepOrStop(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.stopCh:
		return false
	case <-timer.C:
		return true
	}
}

func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > 5*time.Second {
		return 5 * time.Second
	}
	return d
}

func constantTimeTokenMatch(given, expected string) bool {
	if given == "" || expected == "" {
		return false
	}
	gSum := sha256.Sum256([]byte(given))
	eSum := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(gSum[:], eSum[:]) == 1
}

func parseBearerHeader(authHeader string) (string, bool) {
	parts := strings.Fields(strings.TrimSpace(authHeader))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	return parts[1], true
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.MCPEnabled {
		http.NotFound(w, r)
		return
	}

	escapedPath := r.URL.EscapedPath()
	authorized := false

	switch {
	case escapedPath == "/mcp" || escapedPath == "/mcp/":
		tok, ok := parseBearerHeader(r.Header.Get("Authorization"))
		authorized = ok && constantTimeTokenMatch(tok, s.mcpToken)

	case strings.HasPrefix(escapedPath, "/mcp/"):
		rawTail := strings.TrimPrefix(escapedPath, "/mcp/")
		if rawTail == "" {
			tok, ok := parseBearerHeader(r.Header.Get("Authorization"))
			authorized = ok && constantTimeTokenMatch(tok, s.mcpToken)
			break
		}
		lowerTail := strings.ToLower(rawTail)
		if strings.Contains(rawTail, "/") || strings.Contains(lowerTail, "%2f") || strings.Contains(lowerTail, "%5c") {
			http.NotFound(w, r)
			return
		}
		urlTok, err := url.PathUnescape(rawTail)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		authorized = constantTimeTokenMatch(urlTok, s.mcpToken)
		if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); authHdr != "" {
			hdrTok, ok := parseBearerHeader(authHdr)
			authorized = authorized && ok && constantTimeTokenMatch(hdrTok, s.mcpToken)
		}

	default:
		http.NotFound(w, r)
		return
	}

	if !authorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="SolidCraft MCP"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	if s.controlBridge != nil && s.mcpRouter != nil {
		headlessURL, headlessReady, liveURL, liveReady := s.getMCPTargets()
		liveClients := s.controlBridge.LiveClientCount()

		var chosenURL *url.URL
		chosenKey := ""
		if liveClients > 0 && liveReady && liveURL != nil {
			chosenURL = liveURL
			chosenKey = "live"
		} else if headlessReady && headlessURL != nil {
			chosenURL = headlessURL
			chosenKey = "headless"
		} else {
			targetURL, ok := s.waitForMCPTarget(r.Context(), 10*time.Second)
			if !ok {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "MCP backend is starting or unavailable"})
				return
			}
			headlessURL, headlessReady, liveURL, liveReady = s.getMCPTargets()
			if s.controlBridge.LiveClientCount() > 0 && liveReady && liveURL != nil {
				chosenURL = liveURL
				chosenKey = "live"
			} else {
				chosenURL = targetURL
				chosenKey = "headless"
			}
		}
		s.mcpRouter.serveHTTP(w, r, chosenURL, chosenKey, headlessURL, liveURL)
		return
	}

	targetURL, ok := s.waitForMCPTarget(r.Context(), 10*time.Second)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "MCP backend is starting or unavailable"})
		return
	}

	proxy := &httputil.ReverseProxy{
		Transport:     s.mcpTransport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.URL.Path = "/mcp"
			pr.Out.URL.RawPath = ""
			pr.Out.Host = targetURL.Host
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Set("Authorization", "Bearer "+s.mcpToken)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set("Cache-Control", "no-store")
			resp.Header.Set("X-Content-Type-Options", "nosniff")
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("[mcp-proxy] upstream error: %v", err)
			writeJSON(rw, http.StatusBadGateway, map[string]string{"error": "MCP backend request failed"})
		},
	}
	proxy.ServeHTTP(w, r)
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		log.Fatalf("startup error: %v", err)
	}
	defer srv.Close()

	gpuDesc := "none"
	if srv.gpuStatus != nil {
		if srv.gpuStatus.Error != "" {
			gpuDesc = "error:" + srv.gpuStatus.Error
		} else if srv.gpuStatus.LandsOn != "" {
			gpuDesc = srv.gpuStatus.LandsOn
		}
	}
	tokenSource := srv.mcpTokenSource
	if !cfg.MCPEnabled {
		tokenSource = "disabled"
	}

	log.Printf("solidcraft-server listening on %s (site=%s data=%s max_backups=%d upstream=%s mcp_enabled=%v mcp_render_gpu=%s mcp_token_source=%s gpu=%s)",
		cfg.ListenAddr, cfg.SiteDir, cfg.DataDir, cfg.MaxBackups, srv.upstreamVersion, cfg.MCPEnabled, cfg.MCPRenderGPU, tokenSource, gpuDesc)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-sigCtx.Done():
		log.Printf("shutdown signal received; stopping HTTP server and MCP backend")
		closeDone := make(chan struct{})
		go func() {
			srv.Close()
			close(closeDone)
		}()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		_ = httpSrv.Shutdown(shutdownCtx)
		cancel()
		<-closeDone
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}
}
