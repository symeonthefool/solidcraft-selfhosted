// SolidCraft Self-Hosted Browser Sync Shim
//
// Loaded via `import './solidcraft-sync.js';` inside Trunk's `<script type="module">` before
// WASM initialization so that:
//   1. When OPFS is available (HTTPS / localhost), `showSaveFilePicker` and `showOpenFilePicker`
//      render an in-page Server File Dialog backed by OPFS + `/api/files/*` + `/api/rename`
//      (prompting cleanly on first Save & Save As, offering Rename/Delete/Download, and
//      supporting "Import from Computer..."), while hiding `showDirectoryPicker`.
//   2. Portable SolidCraft preferences and root-level OPFS design files are delta-synced with the
//      self-hosted server before WASM reads localStorage or scans OPFS.
//   3. Genuine native FileSystem* handles and streams are preserved so wasm-bindgen `instanceof`
//      checks (`dyn_into::<FileSystemDirectoryHandle>()` etc.) continue to succeed.

const SYNCED_PREF_KEYS = [
  "solidcraft.prefs",
  "rc:solidcraft.prefs",
  "edge:solidcraft.prefs",
  "solidcraft.loading-tone",
  "solidcraft.view-memory",
];

const MANIFEST_STORAGE_KEY = "__solidcraft_sync_manifest_v1";
const PREFS_REV_STORAGE_KEY = "__solidcraft_sync_prefs_rev_v1";
const PENDING_OPEN_SESSION_KEY = "__solidcraft_sync_pending_open_v1";
const LOCAL_FILE_PREFIX = "solidcraft.file.";
const BOOTSTRAP_TIMEOUT_MS = 4000;
const POLL_INTERVAL_MS = 8000;
const PREFS_DEBOUNCE_MS = 250;

const RESERVED_FILES = new Set(["recovery.sc", "recovery.solidcraft", "recovery.json"]);

function isSyncableUserFile(name) {
  if (typeof name !== "string" || name.length === 0 || name.length > 255) return false;
  if (name === "." || name === ".." || name.startsWith(".")) return false;
  if (name.includes("/") || name.includes("\\")) return false;
  for (let i = 0; i < name.length; i++) {
    const code = name.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return false;
  }
  const lower = name.toLowerCase();
  if (RESERVED_FILES.has(lower)) return false;
  if (lower.startsWith("keep-")) return false;
  if (lower.endsWith(".crswap") || lower.endsWith(".tmp") || lower.endsWith(".bak") || lower.endsWith(".base.sc")) {
    return false;
  }
  return true;
}

// Step 1: Clear native OS disk pickers (non-OPFS insecure contexts stay undefined; secure OPFS contexts
// replace showSaveFilePicker and showOpenFilePicker below with the in-browser Server File Dialog).
if (typeof window !== "undefined") {
  for (const prop of ["showOpenFilePicker", "showSaveFilePicker", "showDirectoryPicker"]) {
    try {
      if (typeof Window !== "undefined" && Window.prototype && prop in Window.prototype) {
        delete Window.prototype[prop];
      }
    } catch {}
    try {
      delete window[prop];
    } catch {}
    try {
      Object.defineProperty(window, prop, {
        value: undefined,
        configurable: true,
        writable: true,
      });
    } catch {}
  }
}

// Capture unhooked browser storage primitives before installing hooks.
const origGetItem = Storage.prototype.getItem;
const origSetItem = Storage.prototype.setItem;
const origRemoveItem = Storage.prototype.removeItem;
const origKey = Storage.prototype.key;

const hasOpfs =
  typeof navigator !== "undefined" &&
  Boolean(navigator.storage) &&
  typeof navigator.storage.getDirectory === "function" &&
  typeof FileSystemDirectoryHandle !== "undefined" &&
  typeof FileSystemFileHandle !== "undefined" &&
  typeof FileSystemWritableFileStream !== "undefined";

const origGetDirectory = hasOpfs
  ? (typeof StorageManager !== "undefined" && StorageManager.prototype.getDirectory) ||
    navigator.storage.getDirectory
  : null;
const origGetFileHandle = hasOpfs ? FileSystemDirectoryHandle.prototype.getFileHandle : null;
const origGetDirectoryHandle = hasOpfs ? FileSystemDirectoryHandle.prototype.getDirectoryHandle : null;
const origRemoveEntry = hasOpfs ? FileSystemDirectoryHandle.prototype.removeEntry : null;
const origValues = hasOpfs ? FileSystemDirectoryHandle.prototype.values : null;
const origEntries = hasOpfs ? FileSystemDirectoryHandle.prototype.entries : null;
const origAsyncIterator = hasOpfs ? FileSystemDirectoryHandle.prototype[Symbol.asyncIterator] : null;
const origCreateWritable = hasOpfs ? FileSystemFileHandle.prototype.createWritable : null;
const origStreamClose = hasOpfs
  ? FileSystemWritableFileStream.prototype.close || WritableStream.prototype.close
  : null;
const origStreamAbort = hasOpfs
  ? FileSystemWritableFileStream.prototype.abort || WritableStream.prototype.abort
  : null;
const origQueryPermission =
  hasOpfs && typeof FileSystemHandle !== "undefined" && FileSystemHandle.prototype
    ? FileSystemHandle.prototype.queryPermission
    : null;
const origRequestPermission =
  hasOpfs && typeof FileSystemHandle !== "undefined" && FileSystemHandle.prototype
    ? FileSystemHandle.prototype.requestPermission
    : null;

const rootDirs = new WeakSet();
const rootFileHandles = new WeakMap();
const importFileHandles = new WeakSet();
const pendingReplaceOldName = new WeakMap();
const trackedStreams = new WeakMap();
const activeWriteCounts = new Map();

function beginActiveWrite(name) {
  if (!name) return;
  activeWriteCounts.set(name, (activeWriteCounts.get(name) || 0) + 1);
}

function endActiveWrite(name) {
  if (!name) return;
  const count = activeWriteCounts.get(name) || 0;
  if (count <= 1) {
    activeWriteCounts.delete(name);
  } else {
    activeWriteCounts.set(name, count - 1);
  }
}

function isActivelyWriting(name) {
  return (activeWriteCounts.get(name) || 0) > 0;
}

const serverShas = new Map();
let currentPrefsRevision = 0;
let prefsTimer = null;
let reloadBannerEl = null;
let toastTimer = null;
let bootstrapDone = false;
let initialSyncCompleted = false;

function apiUrl(relPath) {
  return new URL(relPath, document.baseURI || window.location.href).href;
}

function getLocalStorage() {
  try {
    return window.localStorage;
  } catch {
    return null;
  }
}

function safeGetItem(key) {
  const ls = getLocalStorage();
  if (!ls) return null;
  try {
    return origGetItem.call(ls, key);
  } catch {
    return null;
  }
}

function safeSetItem(key, val) {
  const ls = getLocalStorage();
  if (!ls) return;
  try {
    origSetItem.call(ls, key, val);
  } catch {}
}

function safeRemoveItem(key) {
  const ls = getLocalStorage();
  if (!ls) return;
  try {
    origRemoveItem.call(ls, key);
  } catch {}
}

currentPrefsRevision = Number(safeGetItem(PREFS_REV_STORAGE_KEY)) || 0;

function loadManifest() {
  try {
    const raw = safeGetItem(MANIFEST_STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed;
    }
  } catch {}
  return {};
}

function saveManifest(manifest) {
  try {
    safeSetItem(MANIFEST_STORAGE_KEY, JSON.stringify(manifest));
  } catch {}
}

async function sha256Hex(bufferOrBytes) {
  const digest = await crypto.subtle.digest("SHA-256", bufferOrBytes);
  const bytes = new Uint8Array(digest);
  let hex = "";
  for (let i = 0; i < bytes.length; i++) {
    hex += bytes[i].toString(16).padStart(2, "0");
  }
  return hex;
}

function encodeLocalStorageFile(bytes) {
  try {
    const text = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
    return "t" + text;
  } catch {
    let out = "x";
    for (let i = 0; i < bytes.length; i++) {
      out += bytes[i].toString(16).padStart(2, "0");
    }
    return out;
  }
}

function decodeLocalStorageFile(str) {
  if (typeof str !== "string") return new Uint8Array(0);
  if (str.startsWith("t")) {
    return new TextEncoder().encode(str.slice(1));
  }
  if (str.startsWith("x")) {
    const hex = str.slice(1);
    const out = new Uint8Array(Math.floor(hex.length / 2));
    for (let i = 0; i < out.length; i++) {
      out[i] = parseInt(hex.slice(2 * i, 2 * i + 2), 16) || 0;
    }
    return out;
  }
  return new Uint8Array(0);
}

function applyLoadingToneFromLocalStorage() {
  try {
    if (safeGetItem("solidcraft.loading-tone") === "light") {
      document.documentElement.dataset.tone = "light";
    } else {
      delete document.documentElement.dataset.tone;
    }
  } catch {}
}

const SOLIDCRAFT_PREFS_KEYS = new Set(["solidcraft.prefs", "rc:solidcraft.prefs", "edge:solidcraft.prefs"]);
const DISK_PATH_RE = /^\/disk\/[^/]+\/([^/]+)$/;

function canonicalizeDesignPath(p) {
  if (typeof p !== "string") return p;
  if (p.startsWith("/opfs/")) return p;
  const m = DISK_PATH_RE.exec(p);
  if (m && isSyncableUserFile(m[1])) {
    return `/opfs/${m[1]}`;
  }
  return p;
}

function normalizeSolidcraftPrefsString(rawStr) {
  if (typeof rawStr !== "string") return rawStr;
  try {
    const parsed = JSON.parse(rawStr);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return rawStr;
    let changed = false;

    if (Array.isArray(parsed.recent)) {
      const nextRecent = [];
      const seen = new Set();
      let recentChanged = false;
      for (const item of parsed.recent) {
        const mapped = canonicalizeDesignPath(item);
        if (mapped !== item) recentChanged = true;
        if (typeof mapped === "string" && !seen.has(mapped)) {
          seen.add(mapped);
          nextRecent.push(mapped);
        } else {
          recentChanged = true;
        }
      }
      if (recentChanged) {
        parsed.recent = nextRecent;
        changed = true;
      }
    }

    if (parsed.recent_opened_at && typeof parsed.recent_opened_at === "object" && !Array.isArray(parsed.recent_opened_at)) {
      const nextOpened = {};
      let openedChanged = false;
      for (const [k, ts] of Object.entries(parsed.recent_opened_at)) {
        const mapped = canonicalizeDesignPath(k);
        if (mapped !== k) openedChanged = true;
        if (Object.prototype.hasOwnProperty.call(nextOpened, mapped)) {
          openedChanged = true;
          nextOpened[mapped] = Math.max(Number(nextOpened[mapped]) || 0, Number(ts) || 0);
        } else {
          nextOpened[mapped] = ts;
        }
      }
      if (openedChanged) {
        parsed.recent_opened_at = nextOpened;
        changed = true;
      }
    }

    if (Array.isArray(parsed.recent_forgotten)) {
      const nextForgotten = [];
      const seen = new Set();
      let fChanged = false;
      for (const item of parsed.recent_forgotten) {
        const mapped = canonicalizeDesignPath(item);
        if (mapped !== item) fChanged = true;
        if (typeof mapped === "string" && !seen.has(mapped)) {
          seen.add(mapped);
          nextForgotten.push(mapped);
        } else {
          fChanged = true;
        }
      }
      if (fChanged) {
        parsed.recent_forgotten = nextForgotten;
        changed = true;
      }
    }

    return changed ? JSON.stringify(parsed) : rawStr;
  } catch {
    return rawStr;
  }
}

function normalizeLocalStoredPrefs() {
  for (const key of SOLIDCRAFT_PREFS_KEYS) {
    const val = safeGetItem(key);
    if (val === null) continue;
    const norm = normalizeSolidcraftPrefsString(val);
    if (norm !== val) {
      safeSetItem(key, norm);
    }
  }
}

function rewriteRecentDesignInLocalPrefs(oldName, newNameOrNull) {
  if (!oldName) return;
  const oldOpfs = `/opfs/${oldName}`;
  const newOpfs = newNameOrNull ? `/opfs/${newNameOrNull}` : null;
  let anyChanged = false;

  for (const key of SOLIDCRAFT_PREFS_KEYS) {
    const raw = safeGetItem(key);
    if (!raw) continue;
    try {
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) continue;
      let changed = false;

      if (Array.isArray(parsed.recent)) {
        const nextRecent = [];
        const seen = new Set();
        for (const entry of parsed.recent) {
          let mapped = canonicalizeDesignPath(entry);
          if (mapped === oldOpfs) {
            mapped = newOpfs;
          }
          if (mapped !== entry) changed = true;
          if (typeof mapped === "string" && !seen.has(mapped)) {
            seen.add(mapped);
            nextRecent.push(mapped);
          } else {
            changed = true;
          }
        }
        if (changed) parsed.recent = nextRecent;
      }

      if (parsed.recent_opened_at && typeof parsed.recent_opened_at === "object" && !Array.isArray(parsed.recent_opened_at)) {
        const nextOpened = {};
        let openedChanged = false;
        for (const [k, ts] of Object.entries(parsed.recent_opened_at)) {
          let mapped = canonicalizeDesignPath(k);
          if (mapped === oldOpfs) mapped = newOpfs;
          if (mapped !== k) openedChanged = true;
          if (typeof mapped !== "string") {
            openedChanged = true;
            continue;
          }
          if (Object.prototype.hasOwnProperty.call(nextOpened, mapped)) {
            openedChanged = true;
            nextOpened[mapped] = Math.max(Number(nextOpened[mapped]) || 0, Number(ts) || 0);
          } else {
            nextOpened[mapped] = ts;
          }
        }
        if (openedChanged) {
          parsed.recent_opened_at = nextOpened;
          changed = true;
        }
      }

      if (Array.isArray(parsed.recent_forgotten)) {
        const nextForgotten = [];
        const seen = new Set();
        let fChanged = false;
        for (const entry of parsed.recent_forgotten) {
          let mapped = canonicalizeDesignPath(entry);
          if (mapped === oldOpfs) mapped = newOpfs;
          if (mapped !== entry) fChanged = true;
          if (typeof mapped === "string" && !seen.has(mapped)) {
            seen.add(mapped);
            nextForgotten.push(mapped);
          } else {
            fChanged = true;
          }
        }
        if (fChanged) {
          parsed.recent_forgotten = nextForgotten;
          changed = true;
        }
      }

      if (changed) {
        safeSetItem(key, JSON.stringify(parsed));
        anyChanged = true;
      }
    } catch {}
  }

  if (anyChanged) {
    schedulePrefsPush();
  }
}

function collectLocalSyncedPrefs() {
  const items = {};
  for (const key of SYNCED_PREF_KEYS) {
    let val = safeGetItem(key);
    if (val !== null) {
      if (SOLIDCRAFT_PREFS_KEYS.has(key)) {
        val = normalizeSolidcraftPrefsString(val);
      }
      items[key] = val;
    }
  }
  return items;
}

function applyServerPrefs(prefs, emitStorageEvents) {
  if (!prefs || typeof prefs.revision !== "number") return;
  const items = prefs.items && typeof prefs.items === "object" ? prefs.items : {};

  for (const key of SYNCED_PREF_KEYS) {
    const oldVal = safeGetItem(key);
    const hasNew = Object.prototype.hasOwnProperty.call(items, key) && typeof items[key] === "string";
    let newVal = hasNew ? items[key] : null;
    if (newVal !== null && SOLIDCRAFT_PREFS_KEYS.has(key)) {
      newVal = normalizeSolidcraftPrefsString(newVal);
    }
    if (oldVal === newVal) continue;

    if (newVal === null) {
      safeRemoveItem(key);
    } else {
      safeSetItem(key, newVal);
    }
    if (emitStorageEvents) {
      try {
        window.dispatchEvent(
          new StorageEvent("storage", {
            key,
            oldValue: oldVal,
            newValue: newVal,
            url: window.location.href,
            storageArea: getLocalStorage(),
          })
        );
      } catch {}
    }
  }

  currentPrefsRevision = prefs.revision;
  safeSetItem(PREFS_REV_STORAGE_KEY, String(prefs.revision));
  applyLoadingToneFromLocalStorage();
}

async function pushPrefsToServer(keepalive = false) {
  const items = collectLocalSyncedPrefs();
  try {
    const res = await fetch(apiUrl("api/prefs"), {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ items }),
      keepalive,
    });
    if (res.ok) {
      const data = await res.json();
      if (typeof data.revision === "number") {
        currentPrefsRevision = data.revision;
        safeSetItem(PREFS_REV_STORAGE_KEY, String(data.revision));
      }
    }
  } catch (err) {
    console.warn("[solidcraft-sync] failed to save prefs:", err);
  }
}

function schedulePrefsPush() {
  if (prefsTimer !== null) {
    clearTimeout(prefsTimer);
  }
  prefsTimer = setTimeout(() => {
    prefsTimer = null;
    void pushPrefsToServer(false);
  }, PREFS_DEBOUNCE_MS);
}

async function writeOpfsRaw(dirHandle, name, bytes) {
  const fileHandle = await origGetFileHandle.call(dirHandle, name, { create: true });
  const stream = await origCreateWritable.call(fileHandle);
  try {
    await stream.write(bytes);
    await origStreamClose.call(stream);
  } catch (err) {
    if (origStreamAbort) {
      try {
        await origStreamAbort.call(stream);
      } catch {}
    }
    throw err;
  }
}

async function removeOpfsRaw(dirHandle, name) {
  try {
    await origRemoveEntry.call(dirHandle, name);
  } catch (err) {
    if (!err || err.name !== "NotFoundError") throw err;
  }
}

async function uploadDesignBytes(name, bytes, baseSha) {
  const headers = { "Content-Type": "application/octet-stream" };
  if (baseSha) {
    headers["X-Base-SHA256"] = baseSha;
  }
  const res = await fetch(apiUrl(`api/files/${encodeURIComponent(name)}`), {
    method: "PUT",
    headers,
    body: bytes,
  });
  if (!res.ok) {
    let reason = `HTTP ${res.status}`;
    try {
      const txt = await res.text();
      if (txt) reason = txt.trim();
    } catch {}
    throw new Error(`Server sync failed (${reason})`);
  }
  return res.json();
}

async function fetchDesignBytes(name) {
  const res = await fetch(apiUrl(`api/files/${encodeURIComponent(name)}`), {
    cache: "no-store",
  });
  if (!res.ok) {
    throw new Error(`GET ${name}: HTTP ${res.status}`);
  }
  return new Uint8Array(await res.arrayBuffer());
}

function ensureBannerStyles() {
  if (document.getElementById("solidcraft-sync-style")) return;
  const style = document.createElement("style");
  style.id = "solidcraft-sync-style";
  style.textContent = `
    .sc-sync-pill {
      position: fixed;
      top: 12px;
      right: 12px;
      z-index: 2147483647;
      display: flex;
      align-items: center;
      gap: 10px;
      padding: 8px 12px;
      border-radius: 8px;
      background: rgba(30, 34, 42, 0.94);
      color: #f3f4f6;
      border: 1px solid rgba(255, 255, 255, 0.16);
      box-shadow: 0 8px 24px rgba(0, 0, 0, 0.35);
      font: 13px/1.35 system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
    }
    .sc-sync-pill button {
      border: 1px solid rgba(255, 255, 255, 0.22);
      background: rgba(255, 255, 255, 0.1);
      color: inherit;
      border-radius: 5px;
      padding: 4px 10px;
      font: inherit;
      cursor: pointer;
    }
    .sc-sync-pill button.sc-sync-primary {
      background: #2563eb;
      border-color: #3b82f6;
      color: #fff;
    }
    .sc-sync-pill button:hover {
      filter: brightness(1.1);
    }
  `;
  (document.head || document.documentElement).appendChild(style);
}

function dismissReloadBanner() {
  if (reloadBannerEl) {
    reloadBannerEl.remove();
    reloadBannerEl = null;
  }
}

function showReloadBanner(message, options = {}) {
  if (!document.body) return;
  ensureBannerStyles();
  dismissReloadBanner();

  const el = document.createElement("div");
  el.className = "sc-sync-pill";
  el.id = "solidcraft-sync-banner";

  const span = document.createElement("span");
  span.textContent = message;
  el.appendChild(span);

  if (typeof options.onOpen === "function") {
    const openBtn = document.createElement("button");
    openBtn.className = "sc-sync-primary";
    openBtn.textContent = options.openLabel || "Open";
    openBtn.addEventListener("click", async () => {
      openBtn.disabled = true;
      try {
        const res = await options.onOpen({ openBtn });
        if (res !== false) {
          dismissReloadBanner();
        }
      } catch (err) {
        console.warn("[solidcraft-sync] live open failed, reloading page:", err);
        window.location.reload();
      }
    });
    el.appendChild(openBtn);
  }

  const reloadBtn = document.createElement("button");
  if (typeof options.onOpen !== "function") {
    reloadBtn.className = "sc-sync-primary";
  }
  reloadBtn.textContent = "Reload";
  reloadBtn.addEventListener("click", () => window.location.reload());

  const dismissBtn = document.createElement("button");
  dismissBtn.textContent = "Dismiss";
  dismissBtn.addEventListener("click", () => dismissReloadBanner());

  el.append(reloadBtn, dismissBtn);
  document.body.appendChild(el);
  reloadBannerEl = el;
}

function showToast(message, durationMs = 7000) {
  if (!document.body) return;
  ensureBannerStyles();
  if (toastTimer) {
    clearTimeout(toastTimer);
    toastTimer = null;
  }
  const existing = document.getElementById("solidcraft-sync-toast");
  if (existing) existing.remove();
  const el = document.createElement("div");
  el.id = "solidcraft-sync-toast";
  el.className = "sc-sync-pill";
  el.style.top = reloadBannerEl ? "56px" : "12px";
  const span = document.createElement("span");
  span.textContent = message;
  const closeBtn = document.createElement("button");
  closeBtn.textContent = "OK";
  closeBtn.addEventListener("click", () => el.remove());
  el.append(span, closeBtn);
  document.body.appendChild(el);
  toastTimer = setTimeout(() => {
    el.remove();
    toastTimer = null;
  }, durationMs);
}

async function fetchStateWithTimeout(timeoutMs) {
  const ac = new AbortController();
  const timer = setTimeout(() => ac.abort(), timeoutMs);
  try {
    const res = await fetch(apiUrl("api/state"), {
      cache: "no-store",
      signal: ac.signal,
    });
    if (!res.ok) throw new Error(`GET api/state HTTP ${res.status}`);
    return await res.json();
  } finally {
    clearTimeout(timer);
  }
}

function prefsItemsEqual(a, b) {
  for (const key of SYNCED_PREF_KEYS) {
    const va = Object.prototype.hasOwnProperty.call(a, key) ? a[key] : null;
    const vb = Object.prototype.hasOwnProperty.call(b, key) ? b[key] : null;
    if (va !== vb) return false;
  }
  return true;
}

async function reconcilePrefsOnConnect(serverPrefs, emitStorageEvents) {
  if (!serverPrefs || typeof serverPrefs.revision !== "number") return;
  if (serverPrefs.revision > currentPrefsRevision) {
    applyServerPrefs(serverPrefs, emitStorageEvents);
    return;
  }
  const localItems = collectLocalSyncedPrefs();
  const serverItems = serverPrefs.items && typeof serverPrefs.items === "object" ? serverPrefs.items : {};
  if (!prefsItemsEqual(localItems, serverItems) && (Object.keys(localItems).length > 0 || serverPrefs.revision > 0)) {
    await pushPrefsToServer(false);
  } else {
    currentPrefsRevision = serverPrefs.revision;
    safeSetItem(PREFS_REV_STORAGE_KEY, String(serverPrefs.revision));
    applyLoadingToneFromLocalStorage();
  }
}

const ZERO_SHA256 = "0".repeat(64);

async function syncOpfsOnBootstrap(stateFiles) {
  const dir = await origGetDirectory.call(navigator.storage);
  rootDirs.add(dir);

  const manifest = loadManifest();
  const localFiles = new Map();
  const iter = origValues.call(dir);
  while (true) {
    const step = await iter.next();
    if (step.done) break;
    const handle = step.value;
    if (handle.kind !== "file" || !isSyncableUserFile(handle.name)) continue;
    rootFileHandles.set(handle, handle.name);
    try {
      const file = await handle.getFile();
      const bytes = await file.arrayBuffer();
      const sha = await sha256Hex(bytes);
      localFiles.set(handle.name, { handle, sha });
    } catch (err) {
      console.warn(`[solidcraft-sync] failed reading local OPFS file ${handle.name}:`, err);
    }
  }

  serverShas.clear();
  const serverFileNames = new Set();
  const pulledUpdated = [];
  const pulledDeleted = [];

  for (const entry of stateFiles) {
    if (!entry || !isSyncableUserFile(entry.name)) continue;
    serverFileNames.add(entry.name);
    if (isActivelyWriting(entry.name)) continue;

    const local = localFiles.get(entry.name);
    const hasPrev = Object.prototype.hasOwnProperty.call(manifest, entry.name);
    const prevSha = hasPrev ? manifest[entry.name] : null;

    if (!local) {
      const bytes = await fetchDesignBytes(entry.name);
      await writeOpfsRaw(dir, entry.name, bytes);
      const actualSha = await sha256Hex(bytes);
      serverShas.set(entry.name, actualSha);
      manifest[entry.name] = actualSha;
      pulledUpdated.push(entry.name);
      continue;
    }

    if (local.sha === entry.sha256) {
      serverShas.set(entry.name, entry.sha256);
      manifest[entry.name] = entry.sha256;
      continue;
    }

    if (hasPrev && prevSha === local.sha) {
      const bytes = await fetchDesignBytes(entry.name);
      await writeOpfsRaw(dir, entry.name, bytes);
      const actualSha = await sha256Hex(bytes);
      serverShas.set(entry.name, actualSha);
      manifest[entry.name] = actualSha;
      pulledUpdated.push(entry.name);
      continue;
    }

    // Local copy was edited offline (or pre-existing unsynced local file differs from server).
    // If server also changed (or never tracked), sending prevSha || ZERO_SHA256 preserves server's version as a conflict copy.
    const file = await local.handle.getFile();
    const localBytes = await file.arrayBuffer();
    const uploaded = await uploadDesignBytes(entry.name, localBytes, prevSha || ZERO_SHA256);
    serverShas.set(entry.name, uploaded.sha256);
    manifest[entry.name] = uploaded.sha256;
    if (uploaded.conflictCopy) {
      try {
        const conflictBytes = await fetchDesignBytes(uploaded.conflictCopy);
        await writeOpfsRaw(dir, uploaded.conflictCopy, conflictBytes);
        const conflictSha = await sha256Hex(conflictBytes);
        serverShas.set(uploaded.conflictCopy, conflictSha);
        manifest[uploaded.conflictCopy] = conflictSha;
        pulledUpdated.push(uploaded.conflictCopy);
      } catch (err) {
        console.warn("[solidcraft-sync] failed pulling bootstrap conflict copy:", err);
      }
    }
  }

  // Handle files present in local OPFS that are not on the server.
  for (const [name, local] of localFiles.entries()) {
    if (serverFileNames.has(name) || isActivelyWriting(name)) continue;
    const hasPrev = Object.prototype.hasOwnProperty.call(manifest, name);
    if (hasPrev && manifest[name] === local.sha) {
      // Previously synced and unmodified locally; deleted or renamed on another device.
      await removeOpfsRaw(dir, name);
      delete manifest[name];
      pulledDeleted.push(name);
    } else {
      // Pre-existing or offline-created/modified local file: upload to server.
      const file = await local.handle.getFile();
      const bytes = await file.arrayBuffer();
      const uploaded = await uploadDesignBytes(name, bytes, "");
      serverShas.set(name, uploaded.sha256);
      manifest[name] = uploaded.sha256;
    }
  }

  for (const name of Object.keys(manifest)) {
    if (!serverShas.has(name) && !isActivelyWriting(name)) {
      delete manifest[name];
    }
  }
  saveManifest(manifest);
  return { pulledUpdated, pulledDeleted };
}

async function syncLocalStorageFilesOnBootstrap(stateFiles) {
  const ls = getLocalStorage();
  if (!ls) return { pulledUpdated: [], pulledDeleted: [] };

  const manifest = loadManifest();
  const localFiles = new Map();
  for (let i = 0; i < ls.length; i++) {
    const k = origKey.call(ls, i);
    if (!k || !k.startsWith(LOCAL_FILE_PREFIX)) continue;
    const name = k.slice(LOCAL_FILE_PREFIX.length);
    if (!isSyncableUserFile(name)) continue;
    const raw = safeGetItem(k);
    if (raw === null) continue;
    const bytes = decodeLocalStorageFile(raw);
    const sha = await sha256Hex(bytes);
    localFiles.set(name, { bytes, sha });
  }

  serverShas.clear();
  const serverNames = new Set();
  const pulledUpdated = [];
  const pulledDeleted = [];

  for (const entry of stateFiles) {
    if (!entry || !isSyncableUserFile(entry.name)) continue;
    serverNames.add(entry.name);
    if (isActivelyWriting(entry.name)) continue;

    const local = localFiles.get(entry.name);
    const hasPrev = Object.prototype.hasOwnProperty.call(manifest, entry.name);
    const prevSha = hasPrev ? manifest[entry.name] : null;

    if (!local) {
      const bytes = await fetchDesignBytes(entry.name);
      safeSetItem(`${LOCAL_FILE_PREFIX}${entry.name}`, encodeLocalStorageFile(bytes));
      const actualSha = await sha256Hex(bytes);
      serverShas.set(entry.name, actualSha);
      manifest[entry.name] = actualSha;
      pulledUpdated.push(entry.name);
      continue;
    }

    if (local.sha === entry.sha256) {
      serverShas.set(entry.name, entry.sha256);
      manifest[entry.name] = entry.sha256;
      continue;
    }

    if (hasPrev && prevSha === local.sha) {
      const bytes = await fetchDesignBytes(entry.name);
      safeSetItem(`${LOCAL_FILE_PREFIX}${entry.name}`, encodeLocalStorageFile(bytes));
      const actualSha = await sha256Hex(bytes);
      serverShas.set(entry.name, actualSha);
      manifest[entry.name] = actualSha;
      pulledUpdated.push(entry.name);
      continue;
    }

    const uploaded = await uploadDesignBytes(entry.name, local.bytes, prevSha || ZERO_SHA256);
    serverShas.set(entry.name, uploaded.sha256);
    manifest[entry.name] = uploaded.sha256;
    if (uploaded.conflictCopy) {
      try {
        const conflictBytes = await fetchDesignBytes(uploaded.conflictCopy);
        safeSetItem(`${LOCAL_FILE_PREFIX}${uploaded.conflictCopy}`, encodeLocalStorageFile(conflictBytes));
        const conflictSha = await sha256Hex(conflictBytes);
        serverShas.set(uploaded.conflictCopy, conflictSha);
        manifest[uploaded.conflictCopy] = conflictSha;
        pulledUpdated.push(uploaded.conflictCopy);
      } catch (err) {
        console.warn("[solidcraft-sync] failed pulling bootstrap conflict copy:", err);
      }
    }
  }

  for (const [name, local] of localFiles.entries()) {
    if (serverNames.has(name) || isActivelyWriting(name)) continue;
    const hasPrev = Object.prototype.hasOwnProperty.call(manifest, name);
    if (hasPrev && manifest[name] === local.sha) {
      safeRemoveItem(`${LOCAL_FILE_PREFIX}${name}`);
      delete manifest[name];
      pulledDeleted.push(name);
    } else {
      const uploaded = await uploadDesignBytes(name, local.bytes, "");
      serverShas.set(name, uploaded.sha256);
      manifest[name] = uploaded.sha256;
    }
  }

  for (const name of Object.keys(manifest)) {
    if (!serverShas.has(name) && !isActivelyWriting(name)) {
      delete manifest[name];
    }
  }
  saveManifest(manifest);
  return { pulledUpdated, pulledDeleted };
}

let filesSyncPromise = null;

async function bootstrapPrefsAndStartFileSync() {
  let stateFiles = [];
  try {
    const state = await fetchStateWithTimeout(BOOTSTRAP_TIMEOUT_MS);
    await reconcilePrefsOnConnect(state.prefs, false);
    stateFiles = Array.isArray(state.files) ? state.files : [];
  } catch (err) {
    console.warn("[solidcraft-sync] startup state fetch skipped (offline or timeout):", err);
    bootstrapDone = true;
    return;
  }

  filesSyncPromise = (hasOpfs
    ? syncOpfsOnBootstrap(stateFiles)
    : syncLocalStorageFilesOnBootstrap(stateFiles)
  )
    .then(() => {
      initialSyncCompleted = true;
    })
    .catch((err) => {
      console.warn("[solidcraft-sync] startup file sync skipped:", err);
    })
    .finally(() => {
      bootstrapDone = true;
    });

  // In plain-HTTP fallback (no OPFS), WASM reads localStorage files synchronously during startup.
  if (!hasOpfs) {
    await filesSyncPromise;
  }
}

function wrapDirValuesIterator(iter) {
  return {
    [Symbol.asyncIterator]() {
      return this;
    },
    async next() {
      const step = await iter.next();
      if (!step.done && step.value && step.value.kind === "file" && isSyncableUserFile(step.value.name)) {
        rootFileHandles.set(step.value, step.value.name);
      }
      return step;
    },
    return(val) {
      return typeof iter.return === "function" ? iter.return(val) : Promise.resolve({ done: true, value: undefined });
    },
  };
}

function wrapDirEntriesIterator(iter) {
  return {
    [Symbol.asyncIterator]() {
      return this;
    },
    async next() {
      const step = await iter.next();
      if (!step.done && Array.isArray(step.value) && step.value[1]) {
        const handle = step.value[1];
        if (handle.kind === "file" && isSyncableUserFile(handle.name)) {
          rootFileHandles.set(handle, handle.name);
        }
      }
      return step;
    },
    return(val) {
      return typeof iter.return === "function" ? iter.return(val) : Promise.resolve({ done: true, value: undefined });
    },
  };
}

function installHooks() {
  if (hasOpfs) {
    if (typeof FileSystemHandle !== "undefined" && FileSystemHandle.prototype) {
      for (const [permMethod, origPerm] of [
        ["queryPermission", origQueryPermission],
        ["requestPermission", origRequestPermission],
      ]) {
        if (typeof origPerm !== "function") continue;
        FileSystemHandle.prototype[permMethod] = async function permissionWrapper(desc) {
          if (rootFileHandles.has(this) || importFileHandles.has(this) || rootDirs.has(this)) {
            return "granted";
          }
          try {
            if (this.kind === "file" && isSyncableUserFile(this.name)) {
              const dir = await origGetDirectory.call(navigator.storage);
              const cand = await origGetFileHandle.call(dir, this.name, { create: false }).catch(() => null);
              if (cand && typeof this.isSameEntry === "function" && (await this.isSameEntry(cand))) {
                rootFileHandles.set(this, this.name);
                return "granted";
              }
            }
          } catch {}
          return origPerm.call(this, desc);
        };
      }
    }

    const wrappedGetDirectory = async function getDirectory() {
      if (prefsBootstrapPromise) {
        await prefsBootstrapPromise;
      }
      if (filesSyncPromise) {
        await filesSyncPromise;
      }
      const dir = await origGetDirectory.call(this);
      rootDirs.add(dir);
      return dir;
    };

    if (typeof StorageManager !== "undefined" && StorageManager.prototype) {
      StorageManager.prototype.getDirectory = wrappedGetDirectory;
    }
    if (navigator.storage && navigator.storage.getDirectory !== wrappedGetDirectory) {
      try {
        navigator.storage.getDirectory = wrappedGetDirectory;
      } catch {}
    }

    FileSystemDirectoryHandle.prototype.getFileHandle = async function getFileHandle(name, options) {
      const handle = await origGetFileHandle.call(this, name, options);
      if (rootDirs.has(this) && isSyncableUserFile(handle.name)) {
        rootFileHandles.set(handle, handle.name);
      }
      return handle;
    };

    FileSystemDirectoryHandle.prototype.values = function values() {
      const iter = origValues.call(this);
      return rootDirs.has(this) ? wrapDirValuesIterator(iter) : iter;
    };

    if (origEntries) {
      FileSystemDirectoryHandle.prototype.entries = function entries() {
        const iter = origEntries.call(this);
        return rootDirs.has(this) ? wrapDirEntriesIterator(iter) : iter;
      };
    }

    if (origAsyncIterator) {
      FileSystemDirectoryHandle.prototype[Symbol.asyncIterator] =
        origAsyncIterator === origEntries
          ? FileSystemDirectoryHandle.prototype.entries
          : function asyncIterator() {
              const iter = origAsyncIterator.call(this);
              return rootDirs.has(this) ? wrapDirEntriesIterator(iter) : iter;
            };
    }

    FileSystemDirectoryHandle.prototype.removeEntry = async function removeEntry(name, options) {
      await origRemoveEntry.call(this, name, options);
      if (rootDirs.has(this) && isSyncableUserFile(name)) {
        const res = await fetch(apiUrl(`api/files/${encodeURIComponent(name)}`), {
          method: "DELETE",
        });
        if (!res.ok) {
          throw new Error(`Failed deleting ${name} from server: HTTP ${res.status}`);
        }
        serverShas.delete(name);
        const manifest = loadManifest();
        delete manifest[name];
        saveManifest(manifest);
      }
    };

    FileSystemFileHandle.prototype.createWritable = async function createWritable(options) {
      let name = rootFileHandles.get(this);
      if (!name && !importFileHandles.has(this) && isSyncableUserFile(this.name)) {
        try {
          const dir = await origGetDirectory.call(navigator.storage);
          rootDirs.add(dir);
          const cand = await origGetFileHandle.call(dir, this.name, { create: false }).catch(() => null);
          if (cand && typeof this.isSameEntry === "function" && (await this.isSameEntry(cand))) {
            name = this.name;
            rootFileHandles.set(this, name);
          }
        } catch {}
      }
      const stream = await origCreateWritable.call(this, options);
      if (name) {
        beginActiveWrite(name);
        trackedStreams.set(stream, { handle: this, name });
      }
      return stream;
    };

    FileSystemWritableFileStream.prototype.close = async function close() {
      const info = trackedStreams.get(this);
      if (!info) {
        return origStreamClose.call(this);
      }
      trackedStreams.delete(this);
      try {
        await origStreamClose.call(this);

        const file = await info.handle.getFile();
        const bytes = await file.arrayBuffer();
        const baseSha = serverShas.get(info.name) || "";
        const reply = await uploadDesignBytes(info.name, bytes, baseSha);

        serverShas.set(info.name, reply.sha256);
        const manifest = loadManifest();
        manifest[info.name] = reply.sha256;
        saveManifest(manifest);

        const oldToReplace = pendingReplaceOldName.get(info.handle);
        if (oldToReplace) {
          pendingReplaceOldName.delete(info.handle);
          if (oldToReplace !== info.name && isSyncableUserFile(oldToReplace)) {
            try {
              const delRes = await fetch(apiUrl(`api/files/${encodeURIComponent(oldToReplace)}`), {
                method: "DELETE",
              });
              if (delRes.ok) {
                const dir = await origGetDirectory.call(navigator.storage);
                rootDirs.add(dir);
                await removeOpfsRaw(dir, oldToReplace);
                serverShas.delete(oldToReplace);
                delete manifest[oldToReplace];
                saveManifest(manifest);
                rewriteRecentDesignInLocalPrefs(oldToReplace, info.name);
              }
            } catch (err) {
              console.warn(`[solidcraft-sync] failed removing old file ${oldToReplace}:`, err);
            }
          }
        }

        if (reply.conflictCopy) {
          try {
            const dir = await origGetDirectory.call(navigator.storage);
            const conflictBytes = await fetchDesignBytes(reply.conflictCopy);
            await writeOpfsRaw(dir, reply.conflictCopy, conflictBytes);
            const conflictSha = await sha256Hex(conflictBytes);
            serverShas.set(reply.conflictCopy, conflictSha);
            manifest[reply.conflictCopy] = conflictSha;
            saveManifest(manifest);
          } catch (err) {
            console.warn("[solidcraft-sync] failed pulling conflict copy:", err);
          }
          showToast(
            `Saved "${info.name}". Newer server changes from another device were preserved as "${reply.conflictCopy}" (reload to see it in Files).`,
            12000
          );
        }
      } finally {
        endActiveWrite(info.name);
      }
    };

    if (origStreamAbort) {
      FileSystemWritableFileStream.prototype.abort = async function abort(reason) {
        const info = trackedStreams.get(this);
        if (info) {
          trackedStreams.delete(this);
          pendingReplaceOldName.delete(info.handle);
          endActiveWrite(info.name);
        }
        return origStreamAbort.call(this, reason);
      };
    }
  }

  Storage.prototype.setItem = function setItem(key, value) {
    const ls = getLocalStorage();
    const isLocal = this === ls && typeof key === "string";
    const prev = isLocal ? safeGetItem(key) : null;
    origSetItem.call(this, key, value);
    if (!isLocal) return;

    const strVal = String(value);
    if (SYNCED_PREF_KEYS.includes(key)) {
      if (prev !== strVal) {
        schedulePrefsPush();
      }
      return;
    }

    if (!hasOpfs && key.startsWith(LOCAL_FILE_PREFIX)) {
      const name = key.slice(LOCAL_FILE_PREFIX.length);
      if (isSyncableUserFile(name) && prev !== strVal) {
        const bytes = decodeLocalStorageFile(strVal);
        const baseSha = serverShas.get(name) || "";
        beginActiveWrite(name);
        void uploadDesignBytes(name, bytes, baseSha)
          .then((reply) => {
            serverShas.set(name, reply.sha256);
            const manifest = loadManifest();
            manifest[name] = reply.sha256;
            saveManifest(manifest);
          })
          .catch((err) => console.warn("[solidcraft-sync] localStorage fallback upload failed:", err))
          .finally(() => endActiveWrite(name));
      }
    }
  };

  Storage.prototype.removeItem = function removeItem(key) {
    const ls = getLocalStorage();
    const isLocal = this === ls && typeof key === "string";
    const prev = isLocal ? safeGetItem(key) : null;
    origRemoveItem.call(this, key);
    if (!isLocal) return;

    if (SYNCED_PREF_KEYS.includes(key)) {
      if (prev !== null) {
        schedulePrefsPush();
      }
      return;
    }

    if (!hasOpfs && key.startsWith(LOCAL_FILE_PREFIX)) {
      const name = key.slice(LOCAL_FILE_PREFIX.length);
      if (isSyncableUserFile(name) && prev !== null) {
        beginActiveWrite(name);
        void fetch(apiUrl(`api/files/${encodeURIComponent(name)}`), { method: "DELETE" })
          .then(() => {
            serverShas.delete(name);
            const manifest = loadManifest();
            delete manifest[name];
            saveManifest(manifest);
          })
          .catch((err) => console.warn("[solidcraft-sync] localStorage fallback delete failed:", err))
          .finally(() => endActiveWrite(name));
      }
    }
  };
}

const DESIGN_EXT_RE = /\.(sc|solidcraft|scprt|scasm|scdwg|scdwgt)$/i;

let pollInFlight = false;
async function checkForRemoteUpdates() {
  if (!bootstrapDone || pollInFlight) return;
  pollInFlight = true;
  try {
    const state = await fetchStateWithTimeout(4000);
    await reconcilePrefsOnConnect(state.prefs, true);

    const remoteFiles = Array.isArray(state.files) ? state.files : [];
    let updatedFiles = [];
    let deletedFiles = [];

    if (!initialSyncCompleted) {
      const mergeResult = hasOpfs
        ? await syncOpfsOnBootstrap(remoteFiles)
        : await syncLocalStorageFilesOnBootstrap(remoteFiles);
      initialSyncCompleted = true;
      updatedFiles = mergeResult.pulledUpdated;
      deletedFiles = mergeResult.pulledDeleted;
    } else {
      const remoteMap = new Map();
      for (const entry of remoteFiles) {
        if (entry && isSyncableUserFile(entry.name)) {
          remoteMap.set(entry.name, entry.sha256);
        }
      }

      const manifest = loadManifest();
      const dir = hasOpfs ? await origGetDirectory.call(navigator.storage) : null;
      if (dir) {
        rootDirs.add(dir);
      }
      let manifestChanged = false;

      for (const [name, sha] of remoteMap.entries()) {
        if (serverShas.get(name) === sha || isActivelyWriting(name)) {
          continue;
        }
        const bytes = await fetchDesignBytes(name);
        if (isActivelyWriting(name)) {
          continue;
        }
        if (dir) {
          await writeOpfsRaw(dir, name, bytes);
        } else {
          safeSetItem(`${LOCAL_FILE_PREFIX}${name}`, encodeLocalStorageFile(bytes));
        }
        const actualSha = await sha256Hex(bytes);
        serverShas.set(name, actualSha);
        manifest[name] = actualSha;
        manifestChanged = true;
        updatedFiles.push(name);
      }

      for (const name of Array.from(serverShas.keys())) {
        if (remoteMap.has(name) || isActivelyWriting(name)) {
          continue;
        }
        if (dir) {
          await removeOpfsRaw(dir, name);
        } else {
          safeRemoveItem(`${LOCAL_FILE_PREFIX}${name}`);
        }
        serverShas.delete(name);
        if (Object.prototype.hasOwnProperty.call(manifest, name)) {
          delete manifest[name];
        }
        manifestChanged = true;
        deletedFiles.push(name);
      }

      if (manifestChanged) {
        saveManifest(manifest);
      }
    }

    const totalChanged = updatedFiles.length + deletedFiles.length;
    if (totalChanged === 0) {
      return;
    }

    const changedDesignNames = updatedFiles.filter((name) => DESIGN_EXT_RE.test(name));
    if (updatedFiles.length === 1 && deletedFiles.length === 0 && changedDesignNames.length === 1) {
      const targetName = changedDesignNames[0];
      showReloadBanner(`Updated on server: ${targetName}`, {
        openLabel: "Open",
        onOpen: ({ openBtn } = {}) => {
          let unloading = false;
          const markUnloading = () => {
            unloading = true;
          };
          window.addEventListener("pagehide", markUnloading, { once: true });
          try {
            window.sessionStorage.setItem(PENDING_OPEN_SESSION_KEY, targetName);
          } catch {}
          setTimeout(() => {
            if (!unloading) {
              window.removeEventListener("pagehide", markUnloading);
              try {
                if (window.sessionStorage.getItem(PENDING_OPEN_SESSION_KEY) === targetName) {
                  window.sessionStorage.removeItem(PENDING_OPEN_SESSION_KEY);
                }
              } catch {}
              if (openBtn) {
                openBtn.disabled = false;
              }
            }
          }, 500);
          window.location.reload();
          return false;
        },
      });
    } else {
      showReloadBanner(`Designs updated on server (${totalChanged} changed).`);
    }
  } catch {
    // Ignore transient network failures while polling.
  } finally {
    pollInFlight = false;
  }
}

function consumePendingOpenTarget() {
  try {
    const val = window.sessionStorage.getItem(PENDING_OPEN_SESSION_KEY);
    if (val !== null) {
      window.sessionStorage.removeItem(PENDING_OPEN_SESSION_KEY);
    }
    if (val && isSyncableUserFile(val) && DESIGN_EXT_RE.test(val)) {
      return val;
    }
  } catch {}
  return null;
}

async function handlePendingOpenAfterBoot(targetName) {
  if (!targetName) return;
  try {
    const appDeadline = Date.now() + 60000;
    while (Date.now() < appDeadline) {
      if (
        window.solidcraft &&
        typeof window.solidcraft.execute === "function" &&
        !document.getElementById("solidcraft_loading")
      ) {
        break;
      }
      await new Promise((r) => setTimeout(r, 100));
    }
    const app = window.solidcraft;
    if (!app || typeof app.execute !== "function") return;

    try {
      const rec = await app.request("ui.recover");
      if (rec && rec.dialog) {
        await app.request("ui.recover", { action: "later" });
      }
    } catch {}

    const targetPath = `/opfs/${targetName}`;
    const openDeadline = Date.now() + 10000;
    let opened = false;
    while (Date.now() < openDeadline) {
      try {
        await app.execute("doc.open", { path: targetPath });
        opened = true;
        break;
      } catch {
        await new Promise((r) => setTimeout(r, 100));
      }
    }
    if (opened) {
      try {
        await app.request("ui.home", { open: false });
      } catch {}
    }
  } catch (err) {
    console.warn(`[solidcraft-sync] failed auto-opening ${targetName}:`, err);
  }
}

function gateWasmInstantiation(gatePromise) {
  if (typeof WebAssembly !== "object" || !WebAssembly) return;
  const safeGate = Promise.resolve(gatePromise).catch(() => {});
  const origInstantiate = WebAssembly.instantiate;
  const origStreaming = WebAssembly.instantiateStreaming;

  if (typeof origStreaming === "function") {
    WebAssembly.instantiateStreaming = function instantiateStreaming(...args) {
      return Promise.all([Reflect.apply(origStreaming, this, args), safeGate]).then(([res]) => res);
    };
  }
  if (typeof origInstantiate === "function") {
    WebAssembly.instantiate = function instantiate(...args) {
      return Promise.all([Reflect.apply(origInstantiate, this, args), safeGate]).then(([res]) => res);
    };
  }

  safeGate.finally(() => {
    if (typeof origStreaming === "function" && WebAssembly.instantiateStreaming !== origStreaming) {
      WebAssembly.instantiateStreaming = origStreaming;
    }
    if (typeof origInstantiate === "function" && WebAssembly.instantiate !== origInstantiate) {
      WebAssembly.instantiate = origInstantiate;
    }
  });
}

function makeAbortError() {
  try {
    return new DOMException("The user aborted a request.", "AbortError");
  } catch {
    const err = new Error("The user aborted a request.");
    err.name = "AbortError";
    return err;
  }
}

function splitFilename(name) {
  const idx = name.lastIndexOf(".");
  if (idx <= 0 || idx === name.length - 1) {
    return { stem: name, ext: "" };
  }
  return { stem: name.slice(0, idx), ext: name.slice(idx) };
}

function extractDefaultExt(options, suggestedName) {
  if (options && Array.isArray(options.types)) {
    for (const t of options.types) {
      if (!t || !t.accept || typeof t.accept !== "object") continue;
      for (const exts of Object.values(t.accept)) {
        if (Array.isArray(exts)) {
          for (const ext of exts) {
            if (typeof ext === "string" && ext.startsWith(".") && ext.length > 1) {
              return ext;
            }
          }
        }
      }
    }
  }
  const parsed = splitFilename(String(suggestedName || ""));
  if (parsed.ext && parsed.ext.length <= 16) {
    return parsed.ext;
  }
  return ".sc";
}

function normalizeSaveFilename(rawInput, defaultExt) {
  const trimmed = String(rawInput || "").trim();
  if (!trimmed) return "";
  const lower = trimmed.toLowerCase();
  const ext = defaultExt && defaultExt.startsWith(".") ? defaultExt : ".sc";
  if (DESIGN_EXT_RE.test(trimmed) || lower.endsWith(".json") || lower.endsWith(ext.toLowerCase())) {
    return trimmed;
  }
  const parsed = splitFilename(trimmed);
  if (parsed.ext && /^[.][a-z][a-z0-9]{0,9}$/i.test(parsed.ext)) {
    return trimmed;
  }
  return trimmed + ext;
}

function normalizeRenameFilename(rawInput, originalName) {
  const trimmed = String(rawInput || "").trim();
  if (!trimmed) return "";
  const origExt = splitFilename(originalName).ext;
  const lower = trimmed.toLowerCase();
  if (
    !origExt ||
    DESIGN_EXT_RE.test(trimmed) ||
    lower.endsWith(".json") ||
    lower.endsWith(origExt.toLowerCase())
  ) {
    return trimmed;
  }
  const parsed = splitFilename(trimmed);
  if (parsed.ext && /^[.][a-z][a-z0-9]{0,9}$/i.test(parsed.ext)) {
    return trimmed;
  }
  return trimmed + origExt;
}

function formatBytes(size) {
  if (!Number.isFinite(size) || size < 0) return "0 B";
  if (size < 1024) return `${size} B`;
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KB`;
  return `${(size / (1024 * 1024)).toFixed(2)} MB`;
}

function formatMtime(ms) {
  if (!Number.isFinite(ms) || ms <= 0) return "";
  try {
    return new Date(ms).toLocaleString(undefined, {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    });
  } catch {
    return "";
  }
}

async function fetchServerFileList() {
  try {
    const state = await fetchStateWithTimeout(4000);
    await reconcilePrefsOnConnect(state.prefs, true);
    const files = Array.isArray(state.files) ? state.files.filter((f) => f && isSyncableUserFile(f.name)) : [];
    return { files, offline: false };
  } catch {
    const fallback = [];
    if (hasOpfs) {
      try {
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        const iter = origValues.call(dir);
        while (true) {
          const step = await iter.next();
          if (step.done) break;
          const h = step.value;
          if (h.kind !== "file" || !isSyncableUserFile(h.name)) continue;
          rootFileHandles.set(h, h.name);
          const f = await h.getFile();
          fallback.push({
            name: h.name,
            size: f.size,
            sha256: serverShas.get(h.name) || "",
            mtimeMs: f.lastModified || 0,
          });
        }
      } catch {}
    }
    return { files: fallback, offline: true };
  }
}

function ensureUniqueServerName(candidate, existingSet) {
  if (!existingSet.has(candidate)) return candidate;
  const { stem, ext } = splitFilename(candidate);
  for (let i = 2; i < 1000; i++) {
    const next = `${stem} (${i})${ext}`;
    if (!existingSet.has(next)) return next;
  }
  return `${stem} (${Date.now()})${ext}`;
}

function sanitizeImportFilename(raw) {
  const base = String(raw || "import.bin").split(/[/\\]/).pop() || "import.bin";
  let cleaned = "";
  for (let i = 0; i < base.length; i++) {
    const c = base.charCodeAt(i);
    if (c >= 0x20 && c !== 0x7f) {
      cleaned += base[i];
    }
  }
  cleaned = cleaned.replace(/^\.+/, "");
  if (!cleaned) cleaned = "import.bin";
  if (cleaned.length > 200) {
    const { stem, ext } = splitFilename(cleaned);
    cleaned = stem.slice(0, Math.max(1, 200 - ext.length)) + ext;
  }
  return cleaned;
}

function pickLocalComputerFile(acceptStr) {
  return new Promise((resolve) => {
    const input = document.createElement("input");
    input.type = "file";
    if (acceptStr) {
      input.accept = acceptStr;
    }
    input.style.display = "none";
    document.body.appendChild(input);

    let settled = false;
    const finish = (file) => {
      if (settled) return;
      settled = true;
      window.removeEventListener("focus", onWindowFocus);
      input.remove();
      resolve(file || null);
    };
    const onWindowFocus = () => {
      setTimeout(() => {
        if (!settled && (!input.files || input.files.length === 0)) {
          finish(null);
        }
      }, 350);
    };

    input.addEventListener("change", () => finish(input.files && input.files[0] ? input.files[0] : null), { once: true });
    input.addEventListener("cancel", () => finish(null), { once: true });
    window.addEventListener("focus", onWindowFocus);
    input.click();
  });
}

function extractAcceptString(options) {
  if (!options || !Array.isArray(options.types)) return "";
  const exts = [];
  for (const t of options.types) {
    if (!t || !t.accept || typeof t.accept !== "object") continue;
    for (const list of Object.values(t.accept)) {
      if (Array.isArray(list)) {
        for (const ext of list) {
          if (typeof ext === "string" && ext.startsWith(".") && !exts.includes(ext)) {
            exts.push(ext);
          }
        }
      }
    }
  }
  return exts.join(",");
}

function ensureFileDialogStyles() {
  if (document.getElementById("solidcraft-file-dialog-style")) return;
  const style = document.createElement("style");
  style.id = "solidcraft-file-dialog-style";
  style.textContent = `
    #solidcraft-file-dialog-backdrop {
      position: fixed;
      inset: 0;
      z-index: 2147483646;
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 20px;
      background: rgba(12, 15, 20, 0.65);
      backdrop-filter: blur(4px);
      font: 13px/1.4 system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
    }
    #solidcraft-file-dialog {
      width: min(700px, 100%);
      max-height: min(84vh, 660px);
      display: flex;
      flex-direction: column;
      border-radius: 12px;
      overflow: hidden;
      background: #232730;
      color: #eef1f6;
      border: 1px solid rgba(255, 255, 255, 0.14);
      box-shadow: 0 22px 54px rgba(0, 0, 0, 0.52);
    }
    :root[data-tone="light"] #solidcraft-file-dialog {
      background: #f8f9fb;
      color: #181c24;
      border-color: rgba(0, 0, 0, 0.14);
      box-shadow: 0 20px 50px rgba(0, 0, 0, 0.22);
    }
    .sc-fd-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      padding: 14px 18px;
      border-bottom: 1px solid rgba(255, 255, 255, 0.1);
    }
    :root[data-tone="light"] .sc-fd-header {
      border-bottom-color: rgba(0, 0, 0, 0.1);
    }
    .sc-fd-title {
      font-size: 15px;
      font-weight: 600;
      margin: 0;
    }
    .sc-fd-subtitle {
      font-size: 12px;
      opacity: 0.72;
      margin-left: 8px;
      font-weight: 400;
    }
    .sc-fd-close {
      border: none;
      background: transparent;
      color: inherit;
      opacity: 0.7;
      font-size: 18px;
      line-height: 1;
      padding: 4px 8px;
      border-radius: 6px;
      cursor: pointer;
    }
    .sc-fd-close:hover {
      opacity: 1;
      background: rgba(255, 255, 255, 0.08);
    }
    :root[data-tone="light"] .sc-fd-close:hover {
      background: rgba(0, 0, 0, 0.06);
    }
    .sc-fd-section {
      padding: 12px 18px;
      border-bottom: 1px solid rgba(255, 255, 255, 0.08);
    }
    :root[data-tone="light"] .sc-fd-section {
      border-bottom-color: rgba(0, 0, 0, 0.08);
    }
    .sc-fd-row {
      display: flex;
      align-items: center;
      gap: 8px;
    }
    .sc-fd-label {
      font-weight: 500;
      white-space: nowrap;
      font-size: 12px;
      opacity: 0.85;
    }
    .sc-fd-input {
      flex: 1;
      min-width: 0;
      padding: 7px 10px;
      border-radius: 7px;
      border: 1px solid rgba(255, 255, 255, 0.2);
      background: rgba(0, 0, 0, 0.24);
      color: inherit;
      font: inherit;
      outline: none;
    }
    .sc-fd-input:focus {
      border-color: #3b82f6;
      box-shadow: 0 0 0 2px rgba(59, 130, 246, 0.28);
    }
    :root[data-tone="light"] .sc-fd-input {
      background: #ffffff;
      border-color: rgba(0, 0, 0, 0.2);
    }
    .sc-fd-checkbox-row {
      display: flex;
      align-items: center;
      gap: 8px;
      margin-top: 8px;
      font-size: 12px;
      opacity: 0.9;
      cursor: pointer;
      user-select: none;
    }
    .sc-fd-alert {
      margin: 8px 18px 0;
      padding: 8px 12px;
      border-radius: 7px;
      font-size: 12px;
      background: rgba(239, 68, 68, 0.16);
      border: 1px solid rgba(239, 68, 68, 0.45);
      color: #fca5a5;
    }
    :root[data-tone="light"] .sc-fd-alert {
      background: rgba(239, 68, 68, 0.1);
      color: #b91c1c;
    }
    .sc-fd-alert.sc-fd-warn {
      background: rgba(245, 158, 11, 0.16);
      border-color: rgba(245, 158, 11, 0.45);
      color: #fcd34d;
    }
    :root[data-tone="light"] .sc-fd-alert.sc-fd-warn {
      background: rgba(245, 158, 11, 0.12);
      color: #92400e;
    }
    .sc-fd-toolbar {
      display: flex;
      align-items: center;
      gap: 8px;
      padding: 10px 18px;
      border-bottom: 1px solid rgba(255, 255, 255, 0.08);
    }
    :root[data-tone="light"] .sc-fd-toolbar {
      border-bottom-color: rgba(0, 0, 0, 0.08);
    }
    .sc-fd-list {
      flex: 1;
      min-height: 180px;
      overflow-y: auto;
      padding: 6px 10px;
    }
    .sc-fd-empty {
      padding: 28px 16px;
      text-align: center;
      opacity: 0.68;
      font-size: 12.5px;
    }
    .sc-fd-item {
      display: flex;
      align-items: center;
      gap: 8px;
      padding: 7px 10px;
      border-radius: 7px;
      cursor: pointer;
      user-select: none;
    }
    .sc-fd-item:hover {
      background: rgba(255, 255, 255, 0.06);
    }
    :root[data-tone="light"] .sc-fd-item:hover {
      background: rgba(0, 0, 0, 0.05);
    }
    .sc-fd-item.sc-fd-selected {
      background: rgba(59, 130, 246, 0.22);
      outline: 1px solid rgba(59, 130, 246, 0.5);
    }
    :root[data-tone="light"] .sc-fd-item.sc-fd-selected {
      background: rgba(37, 99, 235, 0.14);
    }
    .sc-fd-item-main {
      flex: 1;
      min-width: 0;
      display: flex;
      flex-direction: column;
    }
    .sc-fd-item-name {
      font-weight: 500;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .sc-fd-item-meta {
      font-size: 11px;
      opacity: 0.65;
    }
    .sc-fd-actions {
      display: flex;
      align-items: center;
      gap: 4px;
      flex-shrink: 0;
    }
    .sc-fd-btn {
      border: 1px solid rgba(255, 255, 255, 0.18);
      background: rgba(255, 255, 255, 0.08);
      color: inherit;
      border-radius: 6px;
      padding: 6px 12px;
      font: inherit;
      font-weight: 500;
      cursor: pointer;
      white-space: nowrap;
      text-decoration: none;
      display: inline-flex;
      align-items: center;
      justify-content: center;
    }
    .sc-fd-btn:hover:not(:disabled) {
      background: rgba(255, 255, 255, 0.15);
    }
    :root[data-tone="light"] .sc-fd-btn {
      border-color: rgba(0, 0, 0, 0.18);
      background: #ffffff;
    }
    :root[data-tone="light"] .sc-fd-btn:hover:not(:disabled) {
      background: #f1f3f6;
    }
    .sc-fd-btn:disabled {
      opacity: 0.45;
      cursor: not-allowed;
    }
    .sc-fd-btn-sm {
      padding: 3px 8px;
      font-size: 11.5px;
    }
    .sc-fd-btn-primary {
      background: #2563eb;
      border-color: #3b82f6;
      color: #ffffff;
    }
    .sc-fd-btn-primary:hover:not(:disabled) {
      background: #1d4ed8;
    }
    .sc-fd-btn-danger {
      background: #dc2626;
      border-color: #ef4444;
      color: #ffffff;
    }
    .sc-fd-btn-danger:hover:not(:disabled) {
      background: #b91c1c;
    }
    .sc-fd-footer {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 10px;
      padding: 12px 18px;
      border-top: 1px solid rgba(255, 255, 255, 0.1);
    }
    :root[data-tone="light"] .sc-fd-footer {
      border-top-color: rgba(0, 0, 0, 0.1);
    }
    .sc-fd-footer-right {
      display: flex;
      align-items: center;
      gap: 8px;
    }
  `;
  (document.head || document.documentElement).appendChild(style);
}

let activeFileDialogCancel = null;

function openServerFileDialog({ mode, options = {} }) {
  if (typeof document === "undefined" || !document.body) {
    return Promise.reject(makeAbortError());
  }
  if (typeof activeFileDialogCancel === "function") {
    try {
      activeFileDialogCancel();
    } catch {}
    activeFileDialogCancel = null;
  }

  ensureFileDialogStyles();

  const isSave = mode === "save";
  const rawSuggested = String(options.suggestedName || "").trim();
  const defaultExt = extractDefaultExt(options, rawSuggested);
  const initialSaveName = isSave
    ? normalizeSaveFilename(rawSuggested || `Untitled${defaultExt}`, defaultExt)
    : "";

  return new Promise((resolve, reject) => {
    const prevFocus = document.activeElement;
    const canvas = document.getElementById("solidcraft_canvas");
    if (canvas && typeof canvas.blur === "function") {
      try {
        canvas.blur();
      } catch {}
    }
    if (prevFocus && typeof prevFocus.blur === "function") {
      try {
        prevFocus.blur();
      } catch {}
    }

    const backdrop = document.createElement("div");
    backdrop.id = "solidcraft-file-dialog-backdrop";
    backdrop.setAttribute("role", "dialog");
    backdrop.setAttribute("aria-modal", "true");

    const panel = document.createElement("div");
    panel.id = "solidcraft-file-dialog";
    panel.tabIndex = -1;
    backdrop.appendChild(panel);

    // Bubble-phase containment keeps keyboard/pointer/wheel events working inside modal controls
    // without leaking keystrokes or clicks to eframe/winit listeners on window/document/canvas.
    for (const evName of [
      "keydown",
      "keyup",
      "keypress",
      "beforeinput",
      "input",
      "paste",
      "copy",
      "cut",
      "pointerdown",
      "pointermove",
      "pointerup",
      "mousedown",
      "mousemove",
      "mouseup",
      "click",
      "dblclick",
      "wheel",
      "contextmenu",
    ]) {
      backdrop.addEventListener(evName, (ev) => ev.stopPropagation());
    }

    // State
    let closed = false;
    let allFiles = [];
    let existingMap = new Map();
    let offlineMode = false;
    let sortMode = "newest"; // "newest" | "name"
    let filterText = "";
    let selectedName = null;
    let confirmedOverwriteName = null;
    let editingRenameFrom = null;
    let pendingDeleteConfirm = null;
    let busy = false;

    // Header
    const header = document.createElement("div");
    header.className = "sc-fd-header";
    const titleWrap = document.createElement("div");
    const titleEl = document.createElement("span");
    titleEl.className = "sc-fd-title";
    titleEl.textContent = isSave ? "Save Design to Server" : "Open Design from Server";
    const subEl = document.createElement("span");
    subEl.className = "sc-fd-subtitle";
    subEl.textContent = "/data/designs";
    titleWrap.append(titleEl, subEl);

    const closeXBtn = document.createElement("button");
    closeXBtn.type = "button";
    closeXBtn.className = "sc-fd-close";
    closeXBtn.setAttribute("aria-label", "Close");
    closeXBtn.textContent = "×";
    header.append(titleWrap, closeXBtn);
    panel.appendChild(header);

    // Optional filename section (Save mode)
    let filenameInput = null;
    let replaceRow = null;
    let replaceCheckbox = null;
    if (isSave) {
      const saveSec = document.createElement("div");
      saveSec.className = "sc-fd-section";
      const row = document.createElement("div");
      row.className = "sc-fd-row";
      const lbl = document.createElement("label");
      lbl.className = "sc-fd-label";
      lbl.htmlFor = "sc-dialog-filename";
      lbl.textContent = "File name";
      filenameInput = document.createElement("input");
      filenameInput.id = "sc-dialog-filename";
      filenameInput.type = "text";
      filenameInput.className = "sc-fd-input";
      filenameInput.value = initialSaveName;
      filenameInput.autocomplete = "off";
      filenameInput.spellcheck = false;
      row.append(lbl, filenameInput);
      saveSec.appendChild(row);

      replaceRow = document.createElement("label");
      replaceRow.className = "sc-fd-checkbox-row";
      replaceRow.hidden = true;
      replaceCheckbox = document.createElement("input");
      replaceCheckbox.type = "checkbox";
      replaceCheckbox.id = "sc-dialog-replace-old";
      const replaceText = document.createElement("span");
      replaceText.textContent = `Also remove old "${initialSaveName}" after saving (move/rename)`;
      replaceRow.append(replaceCheckbox, replaceText);
      saveSec.appendChild(replaceRow);

      panel.appendChild(saveSec);
    }

    // Alert box
    const alertEl = document.createElement("div");
    alertEl.className = "sc-fd-alert";
    alertEl.hidden = true;
    panel.appendChild(alertEl);

    // Toolbar
    const toolbar = document.createElement("div");
    toolbar.className = "sc-fd-toolbar";
    const searchInput = document.createElement("input");
    searchInput.id = "sc-dialog-search";
    searchInput.type = "text";
    searchInput.className = "sc-fd-input";
    searchInput.placeholder = "Filter files…";
    searchInput.autocomplete = "off";
    searchInput.spellcheck = false;

    const sortBtn = document.createElement("button");
    sortBtn.type = "button";
    sortBtn.className = "sc-fd-btn sc-fd-btn-sm";
    sortBtn.textContent = "Sort: Newest";

    const refreshBtn = document.createElement("button");
    refreshBtn.type = "button";
    refreshBtn.className = "sc-fd-btn sc-fd-btn-sm";
    refreshBtn.textContent = "Refresh";

    toolbar.append(searchInput, sortBtn, refreshBtn);
    panel.appendChild(toolbar);

    // List container
    const listEl = document.createElement("div");
    listEl.className = "sc-fd-list";
    listEl.id = "sc-dialog-list";
    panel.appendChild(listEl);

    // Footer
    const footer = document.createElement("div");
    footer.className = "sc-fd-footer";
    const footerLeft = document.createElement("div");
    const footerRight = document.createElement("div");
    footerRight.className = "sc-fd-footer-right";

    let importBtn = null;
    if (!isSave) {
      importBtn = document.createElement("button");
      importBtn.type = "button";
      importBtn.id = "sc-dialog-import";
      importBtn.className = "sc-fd-btn";
      importBtn.textContent = "Import from Computer…";
      footerLeft.appendChild(importBtn);
    }

    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.id = "sc-dialog-cancel";
    cancelBtn.className = "sc-fd-btn";
    cancelBtn.textContent = "Cancel";

    const submitBtn = document.createElement("button");
    submitBtn.type = "button";
    submitBtn.id = "sc-dialog-submit";
    submitBtn.className = "sc-fd-btn sc-fd-btn-primary";
    submitBtn.textContent = isSave ? "Save" : "Open";
    if (!isSave) {
      submitBtn.disabled = true;
    }

    footerRight.append(cancelBtn, submitBtn);
    footer.append(footerLeft, footerRight);
    panel.appendChild(footer);

    function showAlert(msg, warn = false) {
      if (!msg) {
        alertEl.hidden = true;
        alertEl.textContent = "";
        alertEl.classList.remove("sc-fd-warn");
        return;
      }
      alertEl.textContent = msg;
      alertEl.classList.toggle("sc-fd-warn", Boolean(warn));
      alertEl.hidden = false;
    }

    function updateSaveControls() {
      if (!isSave || !filenameInput) return;
      const targetName = normalizeSaveFilename(filenameInput.value, defaultExt);
      if (confirmedOverwriteName && targetName !== confirmedOverwriteName) {
        confirmedOverwriteName = null;
        showAlert("");
      }
      const isConfirm = Boolean(confirmedOverwriteName && targetName === confirmedOverwriteName);
      submitBtn.textContent = isConfirm ? "Overwrite" : "Save";
      submitBtn.classList.toggle("sc-fd-btn-danger", isConfirm);
      submitBtn.classList.toggle("sc-fd-btn-primary", !isConfirm);
      submitBtn.disabled = busy || !targetName;

      if (replaceRow && replaceCheckbox) {
        const showReplace =
          Boolean(initialSaveName) &&
          existingMap.has(initialSaveName) &&
          Boolean(targetName) &&
          targetName !== initialSaveName;
        replaceRow.hidden = !showReplace;
        if (!showReplace) {
          replaceCheckbox.checked = false;
        }
      }
    }

    function updateOpenControls() {
      if (isSave) return;
      submitBtn.disabled = busy || !selectedName || !existingMap.has(selectedName);
    }

    function cleanupAndFinish(fn) {
      if (closed) return;
      closed = true;
      if (activeFileDialogCancel === abortDialog) {
        activeFileDialogCancel = null;
      }
      document.removeEventListener("keydown", onDocKeydown, true);
      backdrop.remove();
      if (canvas && typeof canvas.focus === "function") {
        try {
          canvas.focus();
        } catch {}
      } else if (prevFocus && typeof prevFocus.focus === "function") {
        try {
          prevFocus.focus();
        } catch {}
      }
      fn();
    }

    function abortDialog() {
      cleanupAndFinish(() => reject(makeAbortError()));
    }

    activeFileDialogCancel = abortDialog;

    function onDocKeydown(ev) {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        if (editingRenameFrom) {
          editingRenameFrom = null;
          renderList();
          return;
        }
        if (pendingDeleteConfirm) {
          pendingDeleteConfirm = null;
          renderList();
          return;
        }
        abortDialog();
      }
    }
    document.addEventListener("keydown", onDocKeydown, true);

    async function performRename(fromName, rawNewName) {
      const targetName = normalizeRenameFilename(rawNewName, fromName);
      if (!targetName || !isSyncableUserFile(targetName)) {
        showAlert("Enter a valid file name (no slashes, leading dot, or reserved suffixes).");
        return;
      }
      if (targetName === fromName) {
        editingRenameFrom = null;
        renderList();
        return;
      }
      busy = true;
      showAlert("");
      updateSaveControls();
      updateOpenControls();
      try {
        const res = await fetch(apiUrl("api/rename"), {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ from: fromName, to: targetName, overwrite: false }),
        });
        if (res.status === 409) {
          showAlert(`Cannot rename: "${targetName}" already exists.`);
          return;
        }
        if (!res.ok) {
          const txt = await res.text().catch(() => "");
          showAlert(`Rename failed (${txt.trim() || `HTTP ${res.status}`}).`);
          return;
        }
        const rn = await res.json();
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);

        let bytes = null;
        try {
          const fh = await origGetFileHandle.call(dir, fromName, { create: false });
          const f = await fh.getFile();
          bytes = new Uint8Array(await f.arrayBuffer());
        } catch {
          bytes = await fetchDesignBytes(rn.to);
        }
        await writeOpfsRaw(dir, rn.to, bytes);
        await removeOpfsRaw(dir, fromName);

        const actualSha = rn.sha256 || (await sha256Hex(bytes));
        serverShas.delete(fromName);
        serverShas.set(rn.to, actualSha);
        const manifest = loadManifest();
        delete manifest[fromName];
        manifest[rn.to] = actualSha;
        saveManifest(manifest);
        rewriteRecentDesignInLocalPrefs(fromName, rn.to);

        if (selectedName === fromName) {
          selectedName = rn.to;
        }
        if (isSave && filenameInput && filenameInput.value.trim() === fromName) {
          filenameInput.value = rn.to;
        }
        editingRenameFrom = null;
        await reloadFileList();
      } catch (err) {
        showAlert(`Rename failed: ${err && err.message ? err.message : err}`);
      } finally {
        busy = false;
        updateSaveControls();
        updateOpenControls();
      }
    }

    async function performDelete(name) {
      busy = true;
      showAlert("");
      updateSaveControls();
      updateOpenControls();
      try {
        const res = await fetch(apiUrl(`api/files/${encodeURIComponent(name)}`), {
          method: "DELETE",
        });
        if (!res.ok) {
          const txt = await res.text().catch(() => "");
          showAlert(`Delete failed (${txt.trim() || `HTTP ${res.status}`}).`);
          return;
        }
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        await removeOpfsRaw(dir, name);
        serverShas.delete(name);
        const manifest = loadManifest();
        delete manifest[name];
        saveManifest(manifest);
        rewriteRecentDesignInLocalPrefs(name, null);

        if (selectedName === name) {
          selectedName = null;
        }
        pendingDeleteConfirm = null;
        await reloadFileList();
      } catch (err) {
        showAlert(`Delete failed: ${err && err.message ? err.message : err}`);
      } finally {
        busy = false;
        updateSaveControls();
        updateOpenControls();
      }
    }

    async function submitSave() {
      if (!isSave || !filenameInput || busy) return;
      const finalName = normalizeSaveFilename(filenameInput.value, defaultExt);
      if (!finalName || !isSyncableUserFile(finalName)) {
        showAlert("Invalid file name. Avoid slashes, leading dots, and reserved extensions (.bak, .tmp, .crswap).");
        return;
      }

      const existing = existingMap.get(finalName);
      if (existing && confirmedOverwriteName !== finalName) {
        confirmedOverwriteName = finalName;
        showAlert(
          `"${finalName}" already exists on the server. Click Overwrite (or press Enter again) to replace it — the previous version is kept in server backups.`,
          true
        );
        updateSaveControls();
        return;
      }

      busy = true;
      showAlert("");
      updateSaveControls();
      try {
        if (existing && existing.sha256) {
          // User explicitly confirmed overwriting this server revision, so align baseSha with server's current SHA.
          serverShas.set(finalName, existing.sha256);
        }
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        const handle = await origGetFileHandle.call(dir, finalName, { create: true });
        rootFileHandles.set(handle, finalName);
        if (replaceCheckbox && replaceCheckbox.checked && initialSaveName && initialSaveName !== finalName) {
          pendingReplaceOldName.set(handle, initialSaveName);
        }
        cleanupAndFinish(() => resolve(handle));
      } catch (err) {
        busy = false;
        showAlert(`Could not prepare "${finalName}": ${err && err.message ? err.message : err}`);
        updateSaveControls();
      }
    }

    async function submitOpen(overrideName) {
      if (isSave || busy) return;
      const name = overrideName || selectedName;
      const entry = name ? existingMap.get(name) : null;
      if (!entry) return;

      busy = true;
      showAlert("");
      updateOpenControls();
      try {
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);

        let needDownload = true;
        try {
          const existingHandle = await origGetFileHandle.call(dir, entry.name, { create: false });
          const f = await existingHandle.getFile();
          const localBytes = await f.arrayBuffer();
          const localSha = await sha256Hex(localBytes);
          if (!entry.sha256 || localSha === entry.sha256) {
            needDownload = false;
          }
        } catch {}

        if (needDownload) {
          const bytes = await fetchDesignBytes(entry.name);
          await writeOpfsRaw(dir, entry.name, bytes);
          const actualSha = await sha256Hex(bytes);
          serverShas.set(entry.name, actualSha);
          const manifest = loadManifest();
          manifest[entry.name] = actualSha;
          saveManifest(manifest);
        }

        const handle = await origGetFileHandle.call(dir, entry.name, { create: false });
        rootFileHandles.set(handle, entry.name);
        cleanupAndFinish(() => resolve([handle]));
      } catch (err) {
        busy = false;
        showAlert(`Could not open "${name}": ${err && err.message ? err.message : err}`);
        updateOpenControls();
      }
    }

    async function handleImportFromComputer() {
      if (isSave || busy) return;
      const file = await pickLocalComputerFile(extractAcceptString(options));
      if (!file) return;

      busy = true;
      showAlert("");
      updateOpenControls();
      try {
        const bytes = new Uint8Array(await file.arrayBuffer());
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        const safeName = sanitizeImportFilename(file.name);

        if (isSyncableUserFile(safeName) && (DESIGN_EXT_RE.test(safeName) || safeName.toLowerCase().endsWith(".json"))) {
          const targetName = ensureUniqueServerName(safeName, new Set(existingMap.keys()));
          await writeOpfsRaw(dir, targetName, bytes);
          const reply = await uploadDesignBytes(targetName, bytes, "");
          serverShas.set(targetName, reply.sha256);
          const manifest = loadManifest();
          manifest[targetName] = reply.sha256;
          saveManifest(manifest);
          const handle = await origGetFileHandle.call(dir, targetName, { create: false });
          rootFileHandles.set(handle, targetName);
          cleanupAndFinish(() => resolve([handle]));
          return;
        }

        if (!origGetDirectoryHandle) {
          throw new Error("OPFS subdirectory API unavailable");
        }
        const importDir = await origGetDirectoryHandle.call(dir, "__local_imports", { create: true });
        await writeOpfsRaw(importDir, safeName, bytes);
        const handle = await origGetFileHandle.call(importDir, safeName, { create: false });
        importFileHandles.add(handle);
        cleanupAndFinish(() => resolve([handle]));
      } catch (err) {
        busy = false;
        showAlert(`Import failed: ${err && err.message ? err.message : err}`);
        updateOpenControls();
      }
    }

    function renderList() {
      listEl.textContent = "";
      const needle = filterText.trim().toLowerCase();
      let visible = allFiles.filter((f) => !needle || f.name.toLowerCase().includes(needle));
      visible.sort((a, b) => {
        if (sortMode === "name") {
          return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
        }
        if ((b.mtimeMs || 0) !== (a.mtimeMs || 0)) {
          return (b.mtimeMs || 0) - (a.mtimeMs || 0);
        }
        return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
      });

      if (visible.length === 0) {
        const empty = document.createElement("div");
        empty.className = "sc-fd-empty";
        empty.textContent = needle
          ? `No server files match "${filterText.trim()}".`
          : offlineMode
            ? "Offline (showing cached OPFS files)."
            : "No saved designs on the server yet.";
        listEl.appendChild(empty);
        return;
      }

      for (const entry of visible) {
        const row = document.createElement("div");
        row.className = "sc-fd-item";
        row.dataset.filename = entry.name;
        const isSelected = !isSave && selectedName === entry.name;
        if (isSelected) {
          row.classList.add("sc-fd-selected");
        }

        if (editingRenameFrom === entry.name) {
          const renameInput = document.createElement("input");
          renameInput.type = "text";
          renameInput.className = "sc-fd-input sc-fd-rename-input";
          renameInput.value = entry.name;
          renameInput.autocomplete = "off";
          renameInput.spellcheck = false;

          const saveRnBtn = document.createElement("button");
          saveRnBtn.type = "button";
          saveRnBtn.className = "sc-fd-btn sc-fd-btn-sm sc-fd-btn-primary sc-fd-rename-save";
          saveRnBtn.textContent = "Save";

          const cancelRnBtn = document.createElement("button");
          cancelRnBtn.type = "button";
          cancelRnBtn.className = "sc-fd-btn sc-fd-btn-sm sc-fd-rename-cancel";
          cancelRnBtn.textContent = "Cancel";

          saveRnBtn.addEventListener("click", (ev) => {
            ev.stopPropagation();
            void performRename(entry.name, renameInput.value);
          });
          cancelRnBtn.addEventListener("click", (ev) => {
            ev.stopPropagation();
            editingRenameFrom = null;
            renderList();
          });
          renameInput.addEventListener("keydown", (ev) => {
            if (ev.key === "Enter") {
              ev.preventDefault();
              void performRename(entry.name, renameInput.value);
            } else if (ev.key === "Escape") {
              ev.preventDefault();
              editingRenameFrom = null;
              renderList();
            }
          });
          row.append(renameInput, saveRnBtn, cancelRnBtn);
          listEl.appendChild(row);
          setTimeout(() => {
            if (renameInput.isConnected) {
              renameInput.focus();
              const stemLen = splitFilename(entry.name).stem.length;
              renameInput.setSelectionRange(0, stemLen);
            }
          }, 0);
          continue;
        }

        const main = document.createElement("div");
        main.className = "sc-fd-item-main";
        const nameEl = document.createElement("div");
        nameEl.className = "sc-fd-item-name";
        nameEl.textContent = entry.name;
        const metaEl = document.createElement("div");
        metaEl.className = "sc-fd-item-meta";
        const mtimeStr = formatMtime(entry.mtimeMs);
        metaEl.textContent = mtimeStr ? `${formatBytes(entry.size)} · ${mtimeStr}` : formatBytes(entry.size);
        main.append(nameEl, metaEl);

        const actions = document.createElement("div");
        actions.className = "sc-fd-actions";

        if (pendingDeleteConfirm === entry.name) {
          const confirmDelBtn = document.createElement("button");
          confirmDelBtn.type = "button";
          confirmDelBtn.className = "sc-fd-btn sc-fd-btn-sm sc-fd-btn-danger sc-fd-delete-confirm";
          confirmDelBtn.textContent = "Confirm";
          confirmDelBtn.addEventListener("click", (ev) => {
            ev.stopPropagation();
            void performDelete(entry.name);
          });

          const cancelDelBtn = document.createElement("button");
          cancelDelBtn.type = "button";
          cancelDelBtn.className = "sc-fd-btn sc-fd-btn-sm";
          cancelDelBtn.textContent = "Cancel";
          cancelDelBtn.addEventListener("click", (ev) => {
            ev.stopPropagation();
            pendingDeleteConfirm = null;
            renderList();
          });
          actions.append(confirmDelBtn, cancelDelBtn);
        } else {
          const renameBtn = document.createElement("button");
          renameBtn.type = "button";
          renameBtn.className = "sc-fd-btn sc-fd-btn-sm sc-fd-row-rename";
          renameBtn.textContent = "Rename";
          renameBtn.addEventListener("click", (ev) => {
            ev.stopPropagation();
            pendingDeleteConfirm = null;
            editingRenameFrom = entry.name;
            renderList();
          });

          const dlLink = document.createElement("a");
          dlLink.className = "sc-fd-btn sc-fd-btn-sm sc-fd-row-download";
          dlLink.textContent = "Download";
          dlLink.href = apiUrl(`api/files/${encodeURIComponent(entry.name)}`);
          dlLink.setAttribute("download", entry.name);
          dlLink.addEventListener("click", (ev) => ev.stopPropagation());

          const deleteBtn = document.createElement("button");
          deleteBtn.type = "button";
          deleteBtn.className = "sc-fd-btn sc-fd-btn-sm sc-fd-row-delete";
          deleteBtn.textContent = "Delete";
          deleteBtn.addEventListener("click", (ev) => {
            ev.stopPropagation();
            editingRenameFrom = null;
            pendingDeleteConfirm = entry.name;
            renderList();
          });

          actions.append(renameBtn, dlLink, deleteBtn);
        }

        row.addEventListener("click", () => {
          pendingDeleteConfirm = null;
          if (isSave && filenameInput) {
            filenameInput.value = entry.name;
            confirmedOverwriteName = null;
            showAlert("");
            updateSaveControls();
            filenameInput.focus();
          } else {
            selectedName = entry.name;
            updateOpenControls();
            renderList();
          }
        });

        if (!isSave) {
          row.addEventListener("dblclick", (ev) => {
            if (ev.target && ev.target.closest && ev.target.closest(".sc-fd-actions")) {
              return;
            }
            void submitOpen(entry.name);
          });
        }

        row.append(main, actions);
        listEl.appendChild(row);
      }
    }

    async function reloadFileList() {
      const { files, offline } = await fetchServerFileList();
      if (closed) return;
      allFiles = files;
      offlineMode = offline;
      existingMap = new Map(files.map((f) => [f.name, f]));
      if (offline) {
        showAlert("Server unreachable — showing locally cached OPFS files.", true);
      }
      renderList();
      updateSaveControls();
      updateOpenControls();
    }

    // Wire events
    closeXBtn.addEventListener("click", abortDialog);
    cancelBtn.addEventListener("click", abortDialog);
    backdrop.addEventListener("click", (ev) => {
      if (ev.target === backdrop) {
        abortDialog();
      }
    });

    searchInput.addEventListener("input", () => {
      filterText = searchInput.value;
      renderList();
    });

    sortBtn.addEventListener("click", () => {
      sortMode = sortMode === "newest" ? "name" : "newest";
      sortBtn.textContent = sortMode === "newest" ? "Sort: Newest" : "Sort: A–Z";
      renderList();
    });

    refreshBtn.addEventListener("click", () => {
      void reloadFileList();
    });

    if (filenameInput) {
      filenameInput.addEventListener("input", () => {
        confirmedOverwriteName = null;
        showAlert("");
        updateSaveControls();
      });
      filenameInput.addEventListener("keydown", (ev) => {
        if (ev.key === "Enter") {
          ev.preventDefault();
          void submitSave();
        }
      });
    }

    searchInput.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" && !isSave && selectedName) {
        ev.preventDefault();
        void submitOpen();
      }
    });

    submitBtn.addEventListener("click", () => {
      if (isSave) {
        void submitSave();
      } else {
        void submitOpen();
      }
    });

    if (importBtn) {
      importBtn.addEventListener("click", () => {
        void handleImportFromComputer();
      });
    }

    document.body.appendChild(backdrop);
    updateSaveControls();
    updateOpenControls();

    if (isSave && filenameInput) {
      filenameInput.focus();
      const stemLen = splitFilename(filenameInput.value).stem.length;
      filenameInput.setSelectionRange(0, stemLen);
    } else {
      searchInput.focus();
    }

    void reloadFileList();
  });
}

async function showServerSaveFilePicker(options = {}) {
  if (prefsBootstrapPromise) await prefsBootstrapPromise;
  if (filesSyncPromise) await filesSyncPromise;
  return openServerFileDialog({ mode: "save", options });
}

async function showServerOpenFilePicker(options = {}) {
  if (prefsBootstrapPromise) await prefsBootstrapPromise;
  if (filesSyncPromise) await filesSyncPromise;
  return openServerFileDialog({ mode: "open", options });
}

if (typeof window !== "undefined" && hasOpfs && window.isSecureContext) {
  for (const [prop, fn] of [
    ["showSaveFilePicker", showServerSaveFilePicker],
    ["showOpenFilePicker", showServerOpenFilePicker],
  ]) {
    try {
      Object.defineProperty(window, prop, {
        value: fn,
        configurable: true,
        writable: true,
      });
    } catch {
      window[prop] = fn;
    }
  }
}

const pendingOpenTarget = typeof window !== "undefined" ? consumePendingOpenTarget() : null;

installHooks();
normalizeLocalStoredPrefs();
const prefsBootstrapPromise = bootstrapPrefsAndStartFileSync();
gateWasmInstantiation(prefsBootstrapPromise);

if (typeof window !== "undefined") {
  if (pendingOpenTarget) {
    void handlePendingOpenAfterBoot(pendingOpenTarget);
  }
  window.addEventListener("focus", () => {
    void checkForRemoteUpdates();
  });
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden" && prefsTimer !== null) {
      clearTimeout(prefsTimer);
      prefsTimer = null;
      void pushPrefsToServer(true);
    } else if (document.visibilityState === "visible") {
      void checkForRemoteUpdates();
    }
  });
  window.addEventListener("pagehide", () => {
    if (prefsTimer !== null) {
      clearTimeout(prefsTimer);
      prefsTimer = null;
      void pushPrefsToServer(true);
    }
  });
  setInterval(() => {
    if (document.visibilityState === "visible") {
      void checkForRemoteUpdates();
    }
  }, POLL_INTERVAL_MS);
}
