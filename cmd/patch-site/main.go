package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	buildMarker             = "/* @build */"
	syncImportStmt          = "import './solidcraft-sync.js';"
	swAPIBypassLine         = `  const reqPath = request.url.split(/[?#]/)[0]; if (reqPath.startsWith(url("api/")) || reqPath === url("mcp") || reqPath.startsWith(url("mcp/"))) return;`
	swFetchAnchor           = "const request = event.request;"
	swKeepCacheMatchAnchor  = "if (await cache.match(url(file))) return;"
	swCrossCacheReuseMarker = "/* @cross-cache-reuse */"
	swCrossCacheReuseLine   = `          /* @cross-cache-reuse */ for (const other of new Set([CACHE, ...(await caches.keys())])) { if (!other.startsWith(CACHE_PREFIX) || other === name) continue; const prev = await caches.match(url(file), { cacheName: other }).catch(() => null); if (!prev) continue; const prevBody = await prev.arrayBuffer().catch(() => null); if (prevBody && hex(await crypto.subtle.digest("SHA-256", prevBody)) === sha256) { await cache.put(url(file), new Response(prevBody, { headers: prev.headers })); return; } }`
	syncScriptTarget        = "solidcraft-sync.js"
	upstreamVerFile         = "upstream-version.txt"
	syncVerPlaceholder      = "__SOLIDCRAFT_SYNC_VERSION__"
	syncVerFile             = "sync-version.txt"
)

var trailingBuildHashRe = regexp.MustCompile(`-[0-9a-f]{8,64}$`)

// ManifestEntry matches upstream xtask/src/web_offline.rs file manifest records.
type ManifestEntry struct {
	File   string `json:"file"`
	Sha256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// BuildManifest represents build.json written by SolidCraft's web-offline post-build hook.
type BuildManifest struct {
	Version string          `json:"version"`
	Files   []ManifestEntry `json:"files"`
}

func main() {
	siteDir := flag.String("site", "", "Path to extracted /srv/solidcraft directory")
	syncScript := flag.String("sync-script", "", "Path to web/solidcraft-sync.js")
	flag.Parse()

	if *siteDir == "" || *syncScript == "" {
		fmt.Fprintln(os.Stderr, "usage: patch-site --site <dir> --sync-script <file>")
		os.Exit(2)
	}

	if err := PatchSite(*siteDir, *syncScript); err != nil {
		fmt.Fprintf(os.Stderr, "patch-site failed: %v\n", err)
		os.Exit(1)
	}
}

// PatchSite injects solidcraft-sync.js into index.html, adds the /api/ bypass to sw.js,
// writes upstream-version.txt, and recomputes SHA-256 digests in build.json and sw.js.
func PatchSite(siteDir, syncScriptPath string) error {
	buildPath := filepath.Join(siteDir, "build.json")
	rawBuild, err := os.ReadFile(buildPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", buildPath, err)
	}
	var origBuild BuildManifest
	if err := json.Unmarshal(rawBuild, &origBuild); err != nil {
		return fmt.Errorf("parsing %s: %w", buildPath, err)
	}
	semver := extractBaseVersion(strings.TrimSpace(origBuild.Version))
	if semver == "" {
		return errors.New("build.json has empty version")
	}

	if err := os.WriteFile(filepath.Join(siteDir, upstreamVerFile), []byte(semver+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", upstreamVerFile, err)
	}

	rawSyncBytes, err := os.ReadFile(syncScriptPath)
	if err != nil {
		return fmt.Errorf("reading sync script %s: %w", syncScriptPath, err)
	}
	if len(bytes.TrimSpace(rawSyncBytes)) == 0 {
		return errors.New("sync script is empty")
	}
	syncVer := sha256Hex(rawSyncBytes)[:12]
	if err := os.WriteFile(filepath.Join(siteDir, syncVerFile), []byte(syncVer+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", syncVerFile, err)
	}
	stampedSyncBytes := bytes.ReplaceAll(rawSyncBytes, []byte(syncVerPlaceholder), []byte(syncVer))
	if err := os.WriteFile(filepath.Join(siteDir, syncScriptTarget), stampedSyncBytes, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", syncScriptTarget, err)
	}

	indexPath := filepath.Join(siteDir, "index.html")
	indexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", indexPath, err)
	}
	patchedIndex, err := patchIndexHTML(string(indexBytes))
	if err != nil {
		return fmt.Errorf("patching index.html: %w", err)
	}
	if err := os.WriteFile(indexPath, []byte(patchedIndex), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", indexPath, err)
	}

	swPath := filepath.Join(siteDir, "sw.js")
	swBytes, err := os.ReadFile(swPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", swPath, err)
	}

	manifest, err := collectManifest(siteDir)
	if err != nil {
		return fmt.Errorf("collecting site manifest: %w", err)
	}
	manifestJSON, err := marshalNoEscape(manifest)
	if err != nil {
		return fmt.Errorf("marshaling manifest: %w", err)
	}
	digest := sha256Hex(manifestJSON)
	newVersion := fmt.Sprintf("%s-%s", semver, digest[:16])

	patchedSW, err := patchServiceWorker(string(swBytes), newVersion, manifestJSON)
	if err != nil {
		return fmt.Errorf("patching sw.js: %w", err)
	}
	if err := os.WriteFile(swPath, []byte(patchedSW), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", swPath, err)
	}

	newBuildBytes, err := marshalNoEscape(BuildManifest{
		Version: newVersion,
		Files:   manifest,
	})
	if err != nil {
		return fmt.Errorf("marshaling build.json: %w", err)
	}
	if err := os.WriteFile(buildPath, newBuildBytes, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", buildPath, err)
	}

	fmt.Printf("patch-site: upstream=%s version=%s files=%d\n", semver, newVersion, len(manifest))
	return nil
}

func extractBaseVersion(version string) string {
	if loc := trailingBuildHashRe.FindStringIndex(version); loc != nil && loc[0] > 0 {
		return version[:loc[0]]
	}
	return version
}

func patchIndexHTML(html string) (string, error) {
	if !strings.Contains(html, "TrunkApplicationStarted") && !strings.Contains(html, "solidcraft-web") {
		return "", errors.New("expected Trunk bootstrap markers (TrunkApplicationStarted / solidcraft-web) not found in index.html")
	}
	if strings.Contains(html, syncImportStmt) {
		return html, nil
	}

	const tag = `<script type="module">`
	idx := strings.Index(html, tag)
	if idx == -1 {
		return "", errors.New(`<script type="module"> tag not found in index.html`)
	}
	insertAt := idx + len(tag)
	return html[:insertAt] + "\n" + syncImportStmt + html[insertAt:], nil
}

func patchServiceWorker(sw string, newVersion string, manifestJSON []byte) (string, error) {
	if !strings.Contains(sw, `startsWith(url("mcp/"))`) {
		anchorIdx := strings.Index(sw, swFetchAnchor)
		if anchorIdx == -1 {
			return "", fmt.Errorf("expected fetch anchor %q not found in sw.js", swFetchAnchor)
		}
		insertAt := anchorIdx + len(swFetchAnchor)
		sw = sw[:insertAt] + "\n" + swAPIBypassLine + sw[insertAt:]
	}

	if !strings.Contains(sw, swCrossCacheReuseMarker) && strings.Contains(sw, "function keep(") {
		keepIdx := strings.Index(sw, swKeepCacheMatchAnchor)
		if keepIdx == -1 {
			return "", fmt.Errorf("expected keep anchor %q not found in sw.js", swKeepCacheMatchAnchor)
		}
		insertAt := keepIdx + len(swKeepCacheMatchAnchor)
		sw = sw[:insertAt] + "\n" + swCrossCacheReuseLine + sw[insertAt:]
	}

	verJSON, err := marshalNoEscape(newVersion)
	if err != nil {
		return "", err
	}
	replacementLine := fmt.Sprintf("%s const VERSION = %s, FILES = %s;", buildMarker, string(verJSON), string(manifestJSON))

	lines := strings.Split(strings.ReplaceAll(sw, "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, buildMarker) && !found {
			lines[i] = replacementLine
			found = true
		}
	}
	if !found {
		return "", fmt.Errorf("marker line %q not found in sw.js", buildMarker)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func collectManifest(siteDir string) ([]ManifestEntry, error) {
	var entries []ManifestEntry
	hasIndex := false
	hasSync := false

	err := filepath.WalkDir(siteDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(siteDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "sw.js" || rel == "build.json" || rel == upstreamVerFile || rel == syncVerFile || strings.HasPrefix(rel, "fonts/") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if rel == "index.html" {
			hasIndex = true
		}
		if rel == syncScriptTarget {
			hasSync = true
		}
		entries = append(entries, ManifestEntry{
			File:   rel,
			Sha256: sha256Hex(data),
			Size:   len(data),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasIndex {
		return nil, errors.New("site directory is missing index.html")
	}
	if !hasSync {
		return nil, errors.New("site directory is missing solidcraft-sync.js")
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].File < entries[j].File
	})
	return entries, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
