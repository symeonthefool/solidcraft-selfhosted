package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPatchSiteSuccessAndIdempotence(t *testing.T) {
	siteDir := t.TempDir()
	syncPath := filepath.Join(t.TempDir(), "solidcraft-sync.js")

	if err := os.WriteFile(syncPath, []byte("const SYNC_VER = '__SOLIDCRAFT_SYNC_VERSION__';\nconsole.log('sync ready', SYNC_VER);\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	indexHTML := `<!DOCTYPE html>
<html>
<head>
<script type="module">
import init from './solidcraft-web-abcdef123456.js';
const wasm = await init({ module_or_path: './solidcraft-web-abcdef123456_bg.wasm' });
dispatchEvent(new CustomEvent("TrunkApplicationStarted", {detail: {wasm}}));
</script>
</head>
<body></body>
</html>
`
	swJS := `// Service worker
/* @build */ const VERSION = "0.67.1-18292ee63ca48d8a", FILES = [{"file":"index.html","sha256":"00","size":10}];
const RETIRE = VERSION === "dev";
const url = (file) => new URL(file, self.registration.scope).href;
function keep(version, files) {
  return Promise.allSettled(files.map(async ({ file, sha256 }) => {
    try {
      if (await cache.match(url(file))) return;
    } catch {}
  }));
}
self.addEventListener("fetch", (event) => {
  const request = event.request;
  if (RETIRE || request.method !== "GET" || new URL(request.url).origin !== self.location.origin) return;
  event.respondWith(fetch(request));
});
`
	buildJSON := `{"version":"0.67.1-18292ee63ca48d8a","files":[{"file":"index.html","sha256":"00","size":10}]}`

	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte(indexHTML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "sw.js"), []byte(swJS), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "build.json"), []byte(buildJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "solidcraft-web-abcdef123456_bg.wasm"), []byte("wasm-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	// On-demand fonts should be excluded from offline manifest, matching upstream xtask.
	if err := os.MkdirAll(filepath.Join(siteDir, "fonts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "fonts", "BIZUDPGothic-Regular.ttf"), []byte("font"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := PatchSite(siteDir, syncPath); err != nil {
		t.Fatalf("PatchSite failed: %v", err)
	}

	// Verify upstream-version.txt
	verBytes, err := os.ReadFile(filepath.Join(siteDir, "upstream-version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(verBytes)); got != "0.67.1" {
		t.Fatalf("upstream-version.txt = %q, want 0.67.1", got)
	}

	// Verify sync-version.txt and stamped placeholder inside solidcraft-sync.js
	syncVerBytes, err := os.ReadFile(filepath.Join(siteDir, "sync-version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	syncVer := strings.TrimSpace(string(syncVerBytes))
	if len(syncVer) != 12 {
		t.Fatalf("sync-version.txt = %q, want 12-char hex digest prefix", syncVer)
	}
	stampedSyncBytes, err := os.ReadFile(filepath.Join(siteDir, "solidcraft-sync.js"))
	if err != nil {
		t.Fatal(err)
	}
	stampedSync := string(stampedSyncBytes)
	if strings.Contains(stampedSync, "__SOLIDCRAFT_SYNC_VERSION__") || !strings.Contains(stampedSync, syncVer) {
		t.Fatalf("solidcraft-sync.js was not stamped with syncVer %q:\n%s", syncVer, stampedSync)
	}

	// Verify index.html import injection
	patchedIndexBytes, err := os.ReadFile(filepath.Join(siteDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	patchedIndex := string(patchedIndexBytes)
	wantPrefix := "<script type=\"module\">\nimport './solidcraft-sync.js';\nimport init"
	if !strings.Contains(patchedIndex, wantPrefix) {
		t.Fatalf("index.html missing module import at top of Trunk module:\n%s", patchedIndex)
	}

	// Verify sw.js API bypass, cross-cache reuse, and manifest hashes
	patchedSWBytes, err := os.ReadFile(filepath.Join(siteDir, "sw.js"))
	if err != nil {
		t.Fatal(err)
	}
	patchedSW := string(patchedSWBytes)
	if !strings.Contains(patchedSW, `reqPath.startsWith(url("api/"))`) ||
		!strings.Contains(patchedSW, `reqPath === url("mcp")`) ||
		!strings.Contains(patchedSW, `reqPath.startsWith(url("mcp/"))`) {
		t.Fatalf("sw.js missing api/ or mcp bypass:\n%s", patchedSW)
	}
	if !strings.Contains(patchedSW, "/* @cross-cache-reuse */") {
		t.Fatalf("sw.js missing cross-cache reuse marker:\n%s", patchedSW)
	}

	// Verify build.json digests match actual files on disk and exclude fonts/, upstream-version.txt, and sync-version.txt
	newBuildBytes, err := os.ReadFile(filepath.Join(siteDir, "build.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m BuildManifest
	if err := json.Unmarshal(newBuildBytes, &m); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m.Version, "0.67.1-") || m.Version == "0.67.1-18292ee63ca48d8a" {
		t.Fatalf("unexpected rebuilt version: %q", m.Version)
	}
	seen := map[string]ManifestEntry{}
	for _, f := range m.Files {
		seen[f.File] = f
		if strings.HasPrefix(f.File, "fonts/") || f.File == "sw.js" || f.File == "build.json" || f.File == "upstream-version.txt" || f.File == "sync-version.txt" {
			t.Fatalf("excluded file %q should not appear in build.json", f.File)
		}
		diskBytes, err := os.ReadFile(filepath.Join(siteDir, filepath.FromSlash(f.File)))
		if err != nil {
			t.Fatalf("reading listed file %q: %v", f.File, err)
		}
		if gotSha := sha256Hex(diskBytes); gotSha != f.Sha256 {
			t.Fatalf("sha256 mismatch for %q: got %s, disk %s", f.File, f.Sha256, gotSha)
		}
		if len(diskBytes) != f.Size {
			t.Fatalf("size mismatch for %q: got %d, disk %d", f.File, f.Size, len(diskBytes))
		}
	}
	for _, required := range []string{"index.html", "solidcraft-sync.js", "solidcraft-web-abcdef123456_bg.wasm"} {
		if _, ok := seen[required]; !ok {
			t.Fatalf("missing required file %q in build.json", required)
		}
	}
	if !strings.Contains(patchedSW, `const VERSION = "`+m.Version+`"`) {
		t.Fatalf("sw.js VERSION does not match build.json version %q", m.Version)
	}

	// Second run should be idempotent.
	if err := PatchSite(siteDir, syncPath); err != nil {
		t.Fatalf("second PatchSite run failed: %v", err)
	}
	secondBuildBytes, err := os.ReadFile(filepath.Join(siteDir, "build.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(secondBuildBytes) != string(newBuildBytes) {
		t.Fatalf("PatchSite was not idempotent:\nfirst:  %s\nsecond: %s", string(newBuildBytes), string(secondBuildBytes))
	}
}

func TestPatchSiteErrorsOnMissingMarkers(t *testing.T) {
	if _, err := patchIndexHTML("<html><body>no trunk</body></html>"); err == nil {
		t.Fatal("expected error when index.html lacks Trunk markers")
	}
	if _, err := patchServiceWorker("const x = 1;\n", "0.1.0-aaaa", []byte("[]")); err == nil {
		t.Fatal("expected error when sw.js lacks fetch anchor / @build marker")
	}
}
