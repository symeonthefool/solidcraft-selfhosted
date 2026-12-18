package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultListenAddr = ":8080"
	defaultSiteDir    = "/srv/solidcraft"
	defaultDataDir    = "/data"
	defaultMaxBackups = 20
	defaultMaxFileMB  = 256
	maxPrefsBytes     = 8 << 20
	gzipMinBytes      = 1024
)

var (
	immutableAssetRe = regexp.MustCompile(`-[0-9a-f]{8,16}\.(js|css)$`)
	reservedFiles    = map[string]bool{
		"recovery.sc":         true,
		"recovery.solidcraft": true,
		"recovery.json":       true,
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
	ListenAddr   string
	SiteDir      string
	DataDir      string
	MaxBackups   int
	MaxFileBytes int64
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
	Files []FileEntry `json:"files"`
	Prefs PrefsState  `json:"prefs"`
}

type PutFileResponse struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	Sha256       string `json:"sha256"`
	MtimeMs      int64  `json:"mtimeMs"`
	Unchanged    bool   `json:"unchanged,omitempty"`
	ConflictCopy string `json:"conflictCopy,omitempty"`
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
	upstreamVersion string

	fileMu   sync.RWMutex
	shaMu    sync.RWMutex
	shaCache map[string]shaCacheEntry

	prefsMu sync.RWMutex
	prefs   PrefsState
}

func loadConfig() (Config, error) {
	cfg := Config{
		ListenAddr:   envOr("SOLIDCRAFT_LISTEN", defaultListenAddr),
		SiteDir:      envOr("SOLIDCRAFT_SITE_DIR", defaultSiteDir),
		DataDir:      envOr("SOLIDCRAFT_DATA_DIR", defaultDataDir),
		MaxBackups:   defaultMaxBackups,
		MaxFileBytes: defaultMaxFileMB << 20,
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

	return cfg, nil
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

	s := &Server{
		cfg:        cfg,
		designsDir: designsDir,
		backupsDir: backupsDir,
		prefsPath:  filepath.Join(cfg.DataDir, "prefs.json"),
		shaCache:   make(map[string]shaCacheEntry),
		prefs: PrefsState{
			Revision: 0,
			Items:    make(map[string]string),
		},
	}

	if verBytes, err := os.ReadFile(filepath.Join(cfg.SiteDir, "upstream-version.txt")); err == nil {
		s.upstreamVersion = strings.TrimSpace(string(verBytes))
	}

	if err := s.loadPrefs(); err != nil {
		return nil, fmt.Errorf("loading prefs: %w", err)
	}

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

func ValidateDesignName(name string) error {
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
	if reservedFiles[name] || strings.HasPrefix(name, "keep-") ||
		strings.HasSuffix(name, ".crswap") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".base.sc") {
		return errors.New("file name is reserved by SolidCraft")
	}
	return nil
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

// extractRawTail checks both the raw escaped URL tail and decoded string so that encoded
// slashes (%2F / %5C) or traversal sequences are rejected with 400 Bad Request.
func extractSingleSegment(r *http.Request, prefix string) (string, error) {
	escapedPath := r.URL.EscapedPath()
	if !strings.HasPrefix(escapedPath, prefix) {
		return "", errors.New("invalid path prefix")
	}
	rawTail := strings.TrimPrefix(escapedPath, prefix)
	if rawTail == "" || strings.Contains(rawTail, "/") {
		return "", errors.New("invalid path segment")
	}
	lowerTail := strings.ToLower(rawTail)
	if strings.Contains(lowerTail, "%2f") || strings.Contains(lowerTail, "%5c") {
		return "", errors.New("encoded slash not allowed")
	}
	decoded, err := url.PathUnescape(rawTail)
	if err != nil {
		return "", err
	}
	return decoded, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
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
		name, err := extractSingleSegment(r, "/api/files/")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := ValidateDesignName(name); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.handleGetFile(w, r, name)
		case http.MethodPut:
			s.handlePutFile(w, r, name)
		case http.MethodDelete:
			s.handleDeleteFile(w, r, name)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case p == "/api/backups" || p == "/api/backups/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleListBackups(w, r, "")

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
		"designCount":       len(files),
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	files, err := s.listFiles()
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
		Files: files,
		Prefs: prefs,
	})
}

func (s *Server) listFiles() ([]FileEntry, error) {
	s.fileMu.RLock()
	defer s.fileMu.RUnlock()

	dirEntries, err := os.ReadDir(s.designsDir)
	if err != nil {
		return nil, err
	}
	files := make([]FileEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if err := ValidateDesignName(name); err != nil {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		sha, err := s.fileSha(name, filepath.Join(s.designsDir, name), info)
		if err != nil {
			return nil, err
		}
		files = append(files, FileEntry{
			Name:    name,
			Size:    info.Size(),
			Sha256:  sha,
			MtimeMs: info.ModTime().UnixMilli(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
	})
	return files, nil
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

	sha, err := computeFileSha256(fullPath)
	if err != nil {
		return "", err
	}
	s.setCachedSha(name, size, mtimeNano, sha)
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
	fullPath := filepath.Join(s.designsDir, name)
	info, err := os.Stat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		s.fileMu.RUnlock()
		http.NotFound(w, r)
		return
	}
	if err != nil || info.IsDir() {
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

	http.ServeContent(w, r, name, info.ModTime(), f)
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

	targetPath := filepath.Join(s.designsDir, name)
	oldInfo, statErr := os.Stat(targetPath)
	conflictCopy := ""

	if statErr == nil && !oldInfo.IsDir() {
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
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		http.Error(w, statErr.Error(), http.StatusInternalServerError)
		return
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cleanupTmp = false

	newInfo, err := os.Stat(targetPath)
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

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request, name string) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	targetPath := filepath.Join(s.designsDir, name)
	oldInfo, err := os.Stat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		s.deleteCachedSha(name)
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": false})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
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

func (s *Server) createBackupLocked(designName, srcPath, reason, oldSha string, now time.Time) error {
	dir := filepath.Join(s.backupsDir, designName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	ext := filepath.Ext(designName)
	sha8 := oldSha
	if len(sha8) > 8 {
		sha8 = sha8[:8]
	}
	stamp := now.Format("20060102T150405.000Z")

	var dstPath string
	for seq := 0; ; seq++ {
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
		}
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
	ext := filepath.Ext(designName)
	stem := strings.TrimSuffix(designName, ext)
	stamp := now.Format("2006-01-02 15-04-05")

	for seq := 1; ; seq++ {
		var candidate string
		if seq == 1 {
			candidate = fmt.Sprintf("%s (conflict %s)%s", stem, stamp, ext)
		} else {
			candidate = fmt.Sprintf("%s (conflict %s %d)%s", stem, stamp, seq, ext)
		}
		dstPath := filepath.Join(s.designsDir, candidate)
		if _, err := os.Stat(dstPath); errors.Is(err, os.ErrNotExist) {
			if err := copyFileAtomic(srcPath, dstPath); err != nil {
				return "", err
			}
			if info, err := os.Stat(dstPath); err == nil {
				s.setCachedSha(candidate, info.Size(), info.ModTime().UnixNano(), oldSha)
			}
			return candidate, nil
		}
	}
}

func (s *Server) handleBackupSubpath(w http.ResponseWriter, r *http.Request) {
	escapedPath := r.URL.EscapedPath()
	rawTail := strings.TrimPrefix(escapedPath, "/api/backups/")
	if rawTail == "" {
		s.handleListBackups(w, r, "")
		return
	}
	parts := strings.Split(rawTail, "/")
	if len(parts) > 2 {
		http.NotFound(w, r)
		return
	}
	for _, part := range parts {
		lower := strings.ToLower(part)
		if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			http.Error(w, "encoded slash not allowed", http.StatusBadRequest)
			return
		}
	}

	designName, err := url.PathUnescape(parts[0])
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := ValidateDesignName(designName); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if len(parts) == 1 || parts[1] == "" {
		s.handleListBackups(w, r, designName)
		return
	}

	backupFile, err := url.PathUnescape(parts[1])
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := ValidateBackupFileName(backupFile); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.fileMu.RLock()
	fullPath := filepath.Join(s.backupsDir, designName, backupFile)
	info, err := os.Stat(fullPath)
	if errors.Is(err, os.ErrNotExist) || (err == nil && info.IsDir()) {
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
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": backupFile}))
	http.ServeContent(w, r, backupFile, info.ModTime(), f)
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request, filterDesign string) {
	s.fileMu.RLock()
	defer s.fileMu.RUnlock()

	var designs []string
	if filterDesign != "" {
		designs = []string{filterDesign}
	} else {
		dirs, err := os.ReadDir(s.backupsDir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, d := range dirs {
			if d.IsDir() {
				designs = append(designs, d.Name())
			}
		}
	}

	backups := make([]BackupEntry, 0)
	for _, design := range designs {
		dirPath := filepath.Join(s.backupsDir, design)
		entries, err := os.ReadDir(dirPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, de := range entries {
			if de.IsDir() || strings.HasPrefix(de.Name(), ".") {
				continue
			}
			info, err := de.Info()
			if err != nil {
				continue
			}
			backups = append(backups, BackupEntry{
				Design:     design,
				BackupFile: de.Name(),
				Size:       info.Size(),
				MtimeMs:    info.ModTime().UnixMilli(),
			})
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
	if strings.HasSuffix(strings.ToLower(relPath), ".wasm") {
		w.Header().Set("Cache-Control", "no-store")
	} else if immutableAssetRe.MatchString(relPath) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	if r.Method == http.MethodGet &&
		r.Header.Get("Range") == "" &&
		info.Size() >= gzipMinBytes &&
		isCompressibleContentType(ctype) &&
		acceptsGzip(r.Header.Get("Accept-Encoding")) {
		w.Header().Set("Vary", "Accept-Encoding")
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
		if strings.TrimSpace(strings.Split(part, ";")[0]) == "gzip" {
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

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		log.Fatalf("startup error: %v", err)
	}
	log.Printf("solidcraft-server listening on %s (site=%s data=%s max_backups=%d upstream=%s)",
		cfg.ListenAddr, cfg.SiteDir, cfg.DataDir, cfg.MaxBackups, srv.upstreamVersion)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
	}
	log.Fatal(httpSrv.ListenAndServe())
}
