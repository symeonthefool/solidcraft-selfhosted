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
const DISK_ID_MAP_STORAGE_KEY = "__solidcraft_sync_disk_ids_v1";
const LOCAL_FILE_PREFIX = "solidcraft.file.";
const BOOTSTRAP_TIMEOUT_MS = 4000;
const POLL_INTERVAL_MS = 8000;
const PREFS_DEBOUNCE_MS = 250;
const CLIENT_SYNC_VERSION = "__SOLIDCRAFT_SYNC_VERSION__";
const DIALOG_STATE_TIMEOUT_MS = 20000;
const MAX_PATH_BYTES = 1024;
const MAX_PATH_SEGMENTS = 16;
const MAX_DIR_SEGMENTS = MAX_PATH_SEGMENTS - 1;

const RESERVED_FILES = new Set(["recovery.sc", "recovery.solidcraft", "recovery.json"]);
const RESERVED_DIRS = new Set(["display-cache", "__local_imports"]);

const utf8Encoder = new TextEncoder();

function utf8ByteLen(s) {
  return utf8Encoder.encode(String(s || "")).length;
}

function hasControlChars(s) {
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function isSyncableFileSegment(name) {
  if (typeof name !== "string" || name.length === 0) return false;
  if (utf8ByteLen(name) > 255) return false;
  if (name === "." || name === ".." || name.startsWith(".")) return false;
  if (name.includes("/") || name.includes("\\")) return false;
  if (hasControlChars(name)) return false;
  const lower = name.toLowerCase();
  if (RESERVED_FILES.has(lower)) return false;
  if (lower.startsWith("keep-")) return false;
  if (lower.endsWith(".crswap") || lower.endsWith(".tmp") || lower.endsWith(".bak") || lower.endsWith(".base.sc")) {
    return false;
  }
  return true;
}

function isValidDirSegment(name) {
  if (typeof name !== "string" || name.length === 0) return false;
  if (utf8ByteLen(name) > 255) return false;
  if (name === "." || name === ".." || name.startsWith(".")) return false;
  if (name.includes("/") || name.includes("\\")) return false;
  if (hasControlChars(name)) return false;
  const lower = name.toLowerCase();
  if (RESERVED_DIRS.has(lower) || lower.startsWith("channel-")) return false;
  return true;
}

function isValidDirPath(relDir) {
  if (typeof relDir !== "string" || relDir.length === 0) return false;
  if (utf8ByteLen(relDir) > MAX_PATH_BYTES) return false;
  if (relDir.includes("\\") || relDir.startsWith("/") || relDir.endsWith("/")) return false;
  const segs = relDir.split("/");
  if (segs.length === 0 || segs.length > MAX_DIR_SEGMENTS) return false;
  for (const seg of segs) {
    if (!isValidDirSegment(seg)) return false;
  }
  return true;
}

function isSyncableDesignPath(relPath) {
  if (typeof relPath !== "string" || relPath.length === 0) return false;
  if (utf8ByteLen(relPath) > MAX_PATH_BYTES) return false;
  if (relPath.includes("\\") || relPath.startsWith("/") || relPath.endsWith("/")) return false;
  const segs = relPath.split("/");
  if (segs.length === 0 || segs.length > MAX_PATH_SEGMENTS) return false;
  for (let i = 0; i < segs.length - 1; i++) {
    if (!isValidDirSegment(segs[i])) return false;
  }
  return isSyncableFileSegment(segs[segs.length - 1]);
}

function isSyncableUserFile(name) {
  return isSyncableDesignPath(name);
}

function splitRelPath(relPath) {
  const s = String(relPath || "");
  const idx = s.lastIndexOf("/");
  if (idx === -1) return { dir: "", base: s };
  return { dir: s.slice(0, idx), base: s.slice(idx + 1) };
}

function joinRelPath(dir, tail) {
  const d = String(dir || "").replace(/^\/+|\/+$/g, "");
  const t = String(tail || "").replace(/^\/+|\/+$/g, "");
  if (!d) return t;
  if (!t) return d;
  return `${d}/${t}`;
}

function encodeDesignApiPath(relPath) {
  return String(relPath || "")
    .split("/")
    .map((seg) => encodeURIComponent(seg))
    .join("/");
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
const origResolve =
  hasOpfs && typeof FileSystemDirectoryHandle.prototype.resolve === "function"
    ? FileSystemDirectoryHandle.prototype.resolve
    : null;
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
const recentPickedRelPathByBaseName = new Map();
const activeBaseNameToRelPath = new Map();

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

let completedOpfsUploads = 0;
const serverShas = new Map();
let currentPrefsRevision = 0;
let prefsTimer = null;
let deferredPrefsTimer = null;
let prefsPushInFlight = 0;
let prefsPushDeferredUntilSettled = false;
let lastSyncedPrefsItems = null;
let reloadBannerEl = null;

function clearDeferredPrefsTimer() {
  if (deferredPrefsTimer !== null) {
    clearTimeout(deferredPrefsTimer);
    deferredPrefsTimer = null;
  }
}

function scheduleDeferredPrefsFlush() {
  if (deferredPrefsTimer !== null) return;
  deferredPrefsTimer = setTimeout(async () => {
    deferredPrefsTimer = null;
    if (!prefsPushDeferredUntilSettled) return;
    const dlg = await getPreferencesDialogState();
    if (dlg && dlg.applyEnabled) {
      scheduleDeferredPrefsFlush();
      return;
    }
    await pushPrefsToServer(false);
  }, 1000);
}

function getStoredPrefsRevision() {
  const stored = Number(safeGetItem(PREFS_REV_STORAGE_KEY)) || 0;
  if (stored > currentPrefsRevision) {
    currentPrefsRevision = stored;
  }
  return currentPrefsRevision;
}

function setStoredPrefsRevision(rev) {
  if (typeof rev !== "number" || !Number.isFinite(rev)) return;
  currentPrefsRevision = rev;
  safeSetItem(PREFS_REV_STORAGE_KEY, String(rev));
}
let toastTimer = null;
let bootstrapDone = false;
let initialSyncCompleted = false;
let lastDialogDir = "";
let serverUiOutdated = false;
let pendingAutoPickOpenRelPath = null;
let pendingAutoPickTimer = null;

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
const DISK_PATH_RE = /^\/disk\/([^/]+)\/([^/]+)$/;

function loadDiskIdMap() {
  try {
    const raw = safeGetItem(DISK_ID_MAP_STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed;
    }
  } catch {}
  return {};
}

function saveDiskIdMap(map) {
  try {
    safeSetItem(DISK_ID_MAP_STORAGE_KEY, JSON.stringify(map));
  } catch {}
}

function rememberPickedPath(baseName, relPath) {
  if (!baseName || !relPath) return;
  recentPickedRelPathByBaseName.set(baseName, relPath);
  activeBaseNameToRelPath.set(baseName, relPath);
  lastDialogDir = splitRelPath(relPath).dir;
}

function forgetDiskIdsForRelPath(relPath) {
  if (!relPath) return [];
  const map = loadDiskIdMap();
  const removedDiskPaths = [];
  const { base } = splitRelPath(relPath);
  let changed = false;
  for (const [id, mapped] of Object.entries(map)) {
    if (mapped === relPath) {
      removedDiskPaths.push(`/disk/${id}/${base}`);
      delete map[id];
      changed = true;
    }
  }
  if (changed) {
    saveDiskIdMap(map);
  }
  if (activeBaseNameToRelPath.get(base) === relPath) {
    activeBaseNameToRelPath.delete(base);
  }
  return removedDiskPaths;
}

function trackDiskIdsFromPrefs(rawStr) {
  if (typeof rawStr !== "string") return;
  try {
    const parsed = JSON.parse(rawStr);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return;
    if (!Array.isArray(parsed.recent)) return;
    const map = loadDiskIdMap();
    let changed = false;
    for (const item of parsed.recent) {
      const m = typeof item === "string" ? DISK_PATH_RE.exec(item) : null;
      if (!m) continue;
      const diskId = m[1];
      const baseName = m[2];
      if (!Object.prototype.hasOwnProperty.call(map, diskId)) {
        const picked = recentPickedRelPathByBaseName.get(baseName);
        if (picked && splitRelPath(picked).base === baseName) {
          map[diskId] = picked;
          changed = true;
        }
      }
    }
    if (changed) {
      saveDiskIdMap(map);
    }
  } catch {}
}

function canonicalizeDesignPath(p, options = {}) {
  const forServer = Boolean(options.forServer);
  if (typeof p !== "string") return p;
  if (p.startsWith("/opfs/")) return p;
  const m = DISK_PATH_RE.exec(p);
  if (!m) return p;

  const diskId = m[1];
  const baseName = m[2];
  const map = loadDiskIdMap();
  const mappedRel = map[diskId];

  if (mappedRel && mappedRel.includes("/")) {
    if (!isSyncableDesignPath(mappedRel) || splitRelPath(mappedRel).base !== baseName) {
      return null;
    }
    return forServer ? null : p;
  }

  if (isSyncableFileSegment(baseName)) {
    if (forServer && serverShas.size > 0 && !serverShas.has(baseName) && mappedRel !== baseName) {
      return null;
    }
    return `/opfs/${baseName}`;
  }
  return forServer ? null : p;
}

function extractLocalSubfolderRecentEntries(rawStr) {
  const entries = [];
  const openedAt = {};
  const forgotten = new Set();
  if (typeof rawStr !== "string") return { entries, openedAt, forgotten };
  try {
    const parsed = JSON.parse(rawStr);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      return { entries, openedAt, forgotten };
    }
    const map = loadDiskIdMap();
    const isSubfolderDisk = (p) => {
      const m = typeof p === "string" ? DISK_PATH_RE.exec(p) : null;
      if (!m) return false;
      const mapped = map[m[1]];
      return Boolean(mapped && mapped.includes("/") && isSyncableDesignPath(mapped) && splitRelPath(mapped).base === m[2]);
    };
    if (Array.isArray(parsed.recent)) {
      for (const p of parsed.recent) {
        if (isSubfolderDisk(p)) entries.push(p);
      }
    }
    if (parsed.recent_opened_at && typeof parsed.recent_opened_at === "object" && !Array.isArray(parsed.recent_opened_at)) {
      for (const [k, ts] of Object.entries(parsed.recent_opened_at)) {
        if (isSubfolderDisk(k)) openedAt[k] = ts;
      }
    }
    if (Array.isArray(parsed.recent_forgotten)) {
      for (const p of parsed.recent_forgotten) {
        if (isSubfolderDisk(p)) forgotten.add(p);
      }
    }
  } catch {}
  return { entries, openedAt, forgotten };
}

function mergeLocalSubfolderEntriesIntoPrefsString(newRawStr, oldRawStr) {
  if (typeof newRawStr !== "string" || typeof oldRawStr !== "string") return newRawStr;
  const local = extractLocalSubfolderRecentEntries(oldRawStr);
  if (local.entries.length === 0 && Object.keys(local.openedAt).length === 0 && local.forgotten.size === 0) {
    return newRawStr;
  }
  try {
    const parsed = JSON.parse(newRawStr);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return newRawStr;
    let changed = false;

    if (local.entries.length > 0) {
      const cur = Array.isArray(parsed.recent) ? parsed.recent : [];
      const merged = [...local.entries];
      const seen = new Set(local.entries);
      for (const item of cur) {
        if (typeof item === "string" && !seen.has(item)) {
          seen.add(item);
          merged.push(item);
        }
      }
      parsed.recent = merged;
      changed = true;
    }

    if (Object.keys(local.openedAt).length > 0) {
      const curOpened =
        parsed.recent_opened_at && typeof parsed.recent_opened_at === "object" && !Array.isArray(parsed.recent_opened_at)
          ? { ...parsed.recent_opened_at }
          : {};
      for (const [k, ts] of Object.entries(local.openedAt)) {
        if (!Object.prototype.hasOwnProperty.call(curOpened, k)) {
          curOpened[k] = ts;
          changed = true;
        }
      }
      parsed.recent_opened_at = curOpened;
    }

    if (local.forgotten.size > 0) {
      const curF = Array.isArray(parsed.recent_forgotten) ? [...parsed.recent_forgotten] : [];
      const seenF = new Set(curF);
      for (const item of local.forgotten) {
        if (!seenF.has(item)) {
          seenF.add(item);
          curF.push(item);
          changed = true;
        }
      }
      parsed.recent_forgotten = curF;
    }

    return changed ? JSON.stringify(parsed) : newRawStr;
  } catch {
    return newRawStr;
  }
}

function normalizeSolidcraftPrefsString(rawStr, options = {}) {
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
        const mapped = canonicalizeDesignPath(item, options);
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
        const mapped = canonicalizeDesignPath(k, options);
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
      for (const item of parsed.recent_forgotten) {
        const mapped = canonicalizeDesignPath(item, options);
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
    const norm = normalizeSolidcraftPrefsString(val, { forServer: false });
    if (norm !== val) {
      safeSetItem(key, norm);
    }
  }
}

function rewriteRecentDesignInLocalPrefs(oldRelPath, newRelPathOrNull) {
  if (!oldRelPath) return;
  const oldIsRoot = !oldRelPath.includes("/");
  const newIsRoot = Boolean(newRelPathOrNull && !newRelPathOrNull.includes("/"));
  const oldOpfs = oldIsRoot ? `/opfs/${oldRelPath}` : null;
  const newOpfs = newIsRoot ? `/opfs/${newRelPathOrNull}` : null;
  const removedDiskPaths = new Set(forgetDiskIdsForRelPath(oldRelPath));
  let anyChanged = false;

  for (const key of SOLIDCRAFT_PREFS_KEYS) {
    const raw = safeGetItem(key);
    if (!raw) continue;
    try {
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) continue;
      let changed = false;

      const mapPath = (entry) => {
        if (removedDiskPaths.has(entry)) {
          return newOpfs;
        }
        const canonical = canonicalizeDesignPath(entry, { forServer: false });
        if (oldOpfs && canonical === oldOpfs) {
          return newOpfs;
        }
        return canonical;
      };

      if (Array.isArray(parsed.recent)) {
        const nextRecent = [];
        const seen = new Set();
        for (const entry of parsed.recent) {
          const mapped = mapPath(entry);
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
          const mapped = mapPath(k);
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
          const mapped = mapPath(entry);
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

function sortJsonKeys(val) {
  if (Array.isArray(val)) {
    return val.map(sortJsonKeys);
  }
  if (val && typeof val === "object") {
    const out = {};
    for (const k of Object.keys(val).sort()) {
      out[k] = sortJsonKeys(val[k]);
    }
    return out;
  }
  return val;
}

function canonicalizeJsonString(rawStr) {
  if (typeof rawStr !== "string") return rawStr;
  try {
    return JSON.stringify(sortJsonKeys(JSON.parse(rawStr)));
  } catch {
    return rawStr;
  }
}

function areSyncedPrefValuesEqual(key, a, b) {
  if (a === b) return true;
  if (a === null || b === null) return false;
  if (SOLIDCRAFT_PREFS_KEYS.has(key)) {
    const normA = normalizeSolidcraftPrefsString(a, { forServer: false });
    const normB = normalizeSolidcraftPrefsString(b, { forServer: false });
    return canonicalizeJsonString(normA) === canonicalizeJsonString(normB);
  }
  if (key === "solidcraft.view-memory") {
    return canonicalizeJsonString(a) === canonicalizeJsonString(b);
  }
  return a === b;
}

async function getPreferencesDialogState() {
  if (
    typeof window === "undefined" ||
    !window.solidcraft ||
    typeof window.solidcraft.request !== "function" ||
    (typeof document !== "undefined" && document.getElementById("solidcraft_loading"))
  ) {
    return null;
  }
  let timer = null;
  try {
    const res = await Promise.race([
      window.solidcraft.request("ui.prefs", {}),
      new Promise((resolve) => {
        timer = setTimeout(() => resolve(null), 600);
      }),
    ]);
    if (res && typeof res === "object") {
      return {
        open: res.dialog !== null && res.dialog !== undefined,
        dialog: res.dialog || null,
        applyEnabled: Boolean(res.apply_enabled),
      };
    }
  } catch {
    // Ignore transient control API errors while WASM is busy.
  } finally {
    if (timer !== null) {
      clearTimeout(timer);
    }
  }
  return null;
}

function computeMergedServerPrefValue(key, items, oldVal) {
  const hasNew = Object.prototype.hasOwnProperty.call(items, key) && typeof items[key] === "string";
  let newVal = hasNew ? items[key] : null;
  if (newVal !== null && SOLIDCRAFT_PREFS_KEYS.has(key)) {
    newVal = normalizeSolidcraftPrefsString(newVal, { forServer: false });
    if (oldVal !== null) {
      newVal = mergeLocalSubfolderEntriesIntoPrefsString(newVal, oldVal);
    }
  }
  return newVal;
}

function hasSemanticServerPrefsDiff(prefs) {
  if (!prefs || typeof prefs.revision !== "number") return false;
  const items = prefs.items && typeof prefs.items === "object" ? prefs.items : {};
  for (const key of SYNCED_PREF_KEYS) {
    const oldVal = safeGetItem(key);
    const newVal = computeMergedServerPrefValue(key, items, oldVal);
    if (!areSyncedPrefValuesEqual(key, oldVal, newVal)) {
      return true;
    }
  }
  return false;
}

function collectLocalSyncedPrefs(options = { forServer: true }) {
  const forServer = Boolean(options && options.forServer);
  const items = {};
  for (const key of SYNCED_PREF_KEYS) {
    let val = safeGetItem(key);
    if (val !== null) {
      if (SOLIDCRAFT_PREFS_KEYS.has(key)) {
        val = normalizeSolidcraftPrefsString(val, options);
        if (forServer) {
          val = canonicalizeJsonString(val);
        }
      } else if (forServer && key === "solidcraft.view-memory") {
        val = canonicalizeJsonString(val);
      }
      items[key] = val;
    }
  }
  if (
    forServer &&
    Object.prototype.hasOwnProperty.call(items, "solidcraft.prefs") &&
    Object.prototype.hasOwnProperty.call(items, "solidcraft.loading-tone")
  ) {
    try {
      const parsed = JSON.parse(items["solidcraft.prefs"]);
      if (parsed && typeof parsed === "object" && typeof parsed.dark === "boolean") {
        items["solidcraft.loading-tone"] = parsed.dark ? "dark" : "light";
      }
    } catch {}
  }
  return items;
}

function applyServerPrefs(prefs, emitStorageEvents) {
  if (!prefs || typeof prefs.revision !== "number") return;
  const items = prefs.items && typeof prefs.items === "object" ? prefs.items : {};

  for (const key of SYNCED_PREF_KEYS) {
    const oldVal = safeGetItem(key);
    const newVal = computeMergedServerPrefValue(key, items, oldVal);
    if (areSyncedPrefValuesEqual(key, oldVal, newVal)) continue;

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

  setStoredPrefsRevision(prefs.revision);
  lastSyncedPrefsItems = collectLocalSyncedPrefs({ forServer: true });
  applyLoadingToneFromLocalStorage();
}

async function pushPrefsToServer(keepalive = false) {
  if (!keepalive) {
    const dlg = await getPreferencesDialogState();
    if (dlg && dlg.applyEnabled) {
      prefsPushDeferredUntilSettled = true;
      scheduleDeferredPrefsFlush();
      return;
    }
  }
  prefsPushDeferredUntilSettled = false;
  clearDeferredPrefsTimer();

  const items = collectLocalSyncedPrefs({ forServer: true });
  if (lastSyncedPrefsItems !== null && prefsItemsEqual(items, lastSyncedPrefsItems)) {
    return;
  }
  const bodyStr = JSON.stringify({ items });
  prefsPushInFlight++;
  try {
    const res = await fetch(apiUrl("api/prefs"), {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: bodyStr,
      keepalive: Boolean(keepalive && bodyStr.length <= 60000),
    });
    if (res.ok) {
      const data = await res.json();
      lastSyncedPrefsItems = items;
      if (typeof data.revision === "number") {
        setStoredPrefsRevision(data.revision);
      }
    }
  } catch (err) {
    console.warn("[solidcraft-sync] failed to save prefs:", err);
  } finally {
    prefsPushInFlight--;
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

async function getOpfsDirHandle(rootDir, relDir, create) {
  if (!relDir) return rootDir;
  if (!origGetDirectoryHandle) {
    throw new Error("OPFS subdirectory API unavailable");
  }
  let cur = rootDir;
  for (const seg of relDir.split("/")) {
    cur = await origGetDirectoryHandle.call(cur, seg, { create: Boolean(create) });
  }
  return cur;
}

async function getOpfsFileHandleRaw(rootDir, relPath, create) {
  const { dir, base } = splitRelPath(relPath);
  const parentDir = dir ? await getOpfsDirHandle(rootDir, dir, create) : rootDir;
  return origGetFileHandle.call(parentDir, base, { create: Boolean(create) });
}

async function hasOpfsFileRaw(rootDir, relPath) {
  try {
    await getOpfsFileHandleRaw(rootDir, relPath, false);
    return true;
  } catch {
    return false;
  }
}

async function pruneEmptyOpfsParents(rootDir, relDir) {
  let curRel = relDir;
  while (curRel) {
    const { dir: parentRel, base: dirSeg } = splitRelPath(curRel);
    try {
      const targetDir = await getOpfsDirHandle(rootDir, curRel, false);
      const iter = origValues.call(targetDir);
      const first = await iter.next();
      if (first.done) {
        const parentHandle = parentRel ? await getOpfsDirHandle(rootDir, parentRel, false) : rootDir;
        await origRemoveEntry.call(parentHandle, dirSeg);
        curRel = parentRel;
        continue;
      }
    } catch {}
    break;
  }
}

async function writeOpfsRaw(rootDir, relPath, bytes) {
  const fileHandle = await getOpfsFileHandleRaw(rootDir, relPath, true);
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

async function removeOpfsRaw(rootDir, relPath) {
  const { dir, base } = splitRelPath(relPath);
  try {
    const parentDir = dir ? await getOpfsDirHandle(rootDir, dir, false) : rootDir;
    await origRemoveEntry.call(parentDir, base);
  } catch (err) {
    if (!err || err.name !== "NotFoundError") throw err;
  }
  if (dir) {
    await pruneEmptyOpfsParents(rootDir, dir);
  }
}

async function uploadDesignBytes(relPath, bytes, baseSha) {
  const headers = { "Content-Type": "application/octet-stream" };
  if (baseSha) {
    headers["X-Base-SHA256"] = baseSha;
  }
  const res = await fetch(apiUrl(`api/files/${encodeDesignApiPath(relPath)}`), {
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

async function fetchDesignBytes(relPath) {
  const res = await fetch(apiUrl(`api/files/${encodeDesignApiPath(relPath)}`), {
    cache: "no-store",
  });
  if (!res.ok) {
    throw new Error(`GET ${relPath}: HTTP ${res.status}`);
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

function isClientSyncOutdated(state) {
  return Boolean(
    state &&
      typeof state.syncVersion === "string" &&
      state.syncVersion.length > 0 &&
      CLIENT_SYNC_VERSION &&
      !CLIENT_SYNC_VERSION.startsWith("__") &&
      state.syncVersion !== CLIENT_SYNC_VERSION
  );
}

async function triggerClientAppUpdate() {
  if (
    typeof navigator !== "undefined" &&
    "serviceWorker" in navigator &&
    typeof navigator.serviceWorker.getRegistrations === "function"
  ) {
    try {
      const regs = await navigator.serviceWorker.getRegistrations();
      let waitingForSwitch = false;
      let finishSwitch = null;
      let timerId = null;
      const onChange = () => {
        if (timerId !== null) {
          clearTimeout(timerId);
          timerId = null;
        }
        navigator.serviceWorker.removeEventListener("controllerchange", onChange);
        if (finishSwitch) finishSwitch();
      };
      const switchPromise = new Promise((resolve) => {
        finishSwitch = resolve;
      });
      navigator.serviceWorker.addEventListener("controllerchange", onChange);
      await Promise.all(
        regs.map(async (reg) => {
          try {
            await reg.update();
            if (reg.installing || reg.waiting) {
              waitingForSwitch = true;
            }
          } catch {}
        })
      );
      if (waitingForSwitch) {
        timerId = setTimeout(onChange, 2500);
        await switchPromise;
      } else {
        onChange();
      }
    } catch {}
  }
  window.location.reload();
}

function checkServerUiVersion(state) {
  if (!isClientSyncOutdated(state)) return;
  const firstDetect = !serverUiOutdated;
  serverUiOutdated = true;
  if (firstDetect || !reloadBannerEl) {
    showReloadBanner("SolidCraft web UI was updated on the server.", {
      openLabel: "Update UI",
      onOpen: async () => {
        await triggerClientAppUpdate();
        return false;
      },
    });
  }
}

function normalizePrefsItemsForCompare(items) {
  const out = {};
  if (!items || typeof items !== "object") return out;
  for (const key of SYNCED_PREF_KEYS) {
    if (!Object.prototype.hasOwnProperty.call(items, key) || typeof items[key] !== "string") continue;
    let val = items[key];
    if (SOLIDCRAFT_PREFS_KEYS.has(key)) {
      val = canonicalizeJsonString(normalizeSolidcraftPrefsString(val, { forServer: true }));
    } else if (key === "solidcraft.view-memory") {
      val = canonicalizeJsonString(val);
    }
    out[key] = val;
  }
  return out;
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
  if (emitStorageEvents && prefsPushDeferredUntilSettled) {
    const dlg = await getPreferencesDialogState();
    if (dlg && dlg.applyEnabled) {
      return;
    }
    prefsPushDeferredUntilSettled = false;
    clearDeferredPrefsTimer();
    const currentLocal = collectLocalSyncedPrefs({ forServer: true });
    if (lastSyncedPrefsItems === null || !prefsItemsEqual(currentLocal, lastSyncedPrefsItems)) {
      await pushPrefsToServer(false);
      return;
    }
  }
  if (emitStorageEvents && (prefsTimer !== null || prefsPushInFlight > 0)) {
    return;
  }
  const localRev = getStoredPrefsRevision();
  if (serverPrefs.revision > localRev) {
    if (emitStorageEvents) {
      if (!hasSemanticServerPrefsDiff(serverPrefs)) {
        setStoredPrefsRevision(serverPrefs.revision);
        lastSyncedPrefsItems = collectLocalSyncedPrefs({ forServer: true });
        applyLoadingToneFromLocalStorage();
        return;
      }
      const dlg = await getPreferencesDialogState();
      if (dlg && (dlg.open || dlg.applyEnabled)) {
        return;
      }
    }
    applyServerPrefs(serverPrefs, emitStorageEvents);
    return;
  }
  const localItems = collectLocalSyncedPrefs({ forServer: true });
  const rawServerItems = serverPrefs.items && typeof serverPrefs.items === "object" ? serverPrefs.items : {};
  const serverItems = normalizePrefsItemsForCompare(rawServerItems);
  if (!prefsItemsEqual(localItems, serverItems) && (Object.keys(localItems).length > 0 || serverPrefs.revision > 0)) {
    await pushPrefsToServer(false);
  } else {
    setStoredPrefsRevision(serverPrefs.revision);
    lastSyncedPrefsItems = localItems;
    applyLoadingToneFromLocalStorage();
  }
}

const ZERO_SHA256 = "0".repeat(64);

async function scanLocalOpfsFiles(rootDir) {
  const localFiles = new Map();
  const localDirs = new Set();

  async function walk(dirHandle, relPrefix, segDepth) {
    const iter = origValues.call(dirHandle);
    while (true) {
      const step = await iter.next();
      if (step.done) break;
      const handle = step.value;
      if (!handle) continue;
      const relPath = relPrefix ? `${relPrefix}/${handle.name}` : handle.name;
      if (utf8ByteLen(relPath) > MAX_PATH_BYTES) continue;

      if (handle.kind === "directory") {
        if (segDepth + 1 > MAX_DIR_SEGMENTS || !isValidDirSegment(handle.name)) {
          continue;
        }
        localDirs.add(relPath);
        await walk(handle, relPath, segDepth + 1);
        continue;
      }

      if (handle.kind !== "file" || !isSyncableFileSegment(handle.name)) continue;
      rootFileHandles.set(handle, relPath);
      try {
        const file = await handle.getFile();
        const bytes = await file.arrayBuffer();
        const sha = await sha256Hex(bytes);
        localFiles.set(relPath, { handle, file, sha });
      } catch (err) {
        console.warn(`[solidcraft-sync] failed reading local OPFS file ${relPath}:`, err);
      }
    }
  }

  await walk(rootDir, "", 0);
  return { localFiles, localDirs };
}

async function syncOpfsOnBootstrap(stateFiles) {
  const dir = await origGetDirectory.call(navigator.storage);
  rootDirs.add(dir);

  const manifest = loadManifest();
  const { localFiles } = await scanLocalOpfsFiles(dir);

  serverShas.clear();
  const serverFileNames = new Set();
  const pulledUpdated = [];
  const pulledDeleted = [];

  for (const entry of stateFiles) {
    if (!entry || !isSyncableDesignPath(entry.name)) continue;
    serverFileNames.add(entry.name);
    if (isActivelyWriting(entry.name)) continue;

    const isSubfolder = entry.name.includes("/");
    const local = localFiles.get(entry.name);
    const hasPrev = Object.prototype.hasOwnProperty.call(manifest, entry.name);
    const prevSha = hasPrev ? manifest[entry.name] : null;

    if (!local) {
      if (isSubfolder) {
        // Subfolder designs load on demand in the browser picker to avoid downloading
        // large nested host directories at page boot.
        serverShas.set(entry.name, entry.sha256);
        continue;
      }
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
    if (!isSyncableFileSegment(name)) continue;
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
    if (!entry || entry.name.includes("/") || !isSyncableFileSegment(entry.name)) continue;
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
    checkServerUiVersion(state);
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

async function resolveOpfsHandlePath(handle) {
  if (!handle || handle.kind !== "file") return null;
  const cached = rootFileHandles.get(handle);
  if (cached) return cached;
  if (importFileHandles.has(handle) || !isSyncableFileSegment(handle.name)) return null;

  if (filesSyncPromise) {
    try {
      await filesSyncPromise;
    } catch {}
  }

  try {
    const dir = await origGetDirectory.call(navigator.storage);
    rootDirs.add(dir);
    if (origResolve) {
      const parts = await origResolve.call(dir, handle);
      if (Array.isArray(parts) && parts.length > 0) {
        const rel = parts.join("/");
        if (isSyncableDesignPath(rel)) {
          rootFileHandles.set(handle, rel);
          return rel;
        }
        return null;
      }
    }
    const cand = await origGetFileHandle.call(dir, handle.name, { create: false }).catch(() => null);
    if (cand && typeof handle.isSameEntry === "function" && (await handle.isSameEntry(cand))) {
      rootFileHandles.set(handle, handle.name);
      return handle.name;
    }
  } catch {}
  return null;
}

function wrapDirValuesIterator(iter) {
  return {
    [Symbol.asyncIterator]() {
      return this;
    },
    async next() {
      const step = await iter.next();
      if (!step.done && step.value && step.value.kind === "file" && isSyncableFileSegment(step.value.name)) {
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
        if (handle.kind === "file" && isSyncableFileSegment(handle.name)) {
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
          const resolved = await resolveOpfsHandlePath(this);
          if (resolved) {
            return "granted";
          }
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
      if (rootDirs.has(this) && isSyncableFileSegment(handle.name)) {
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
      if (rootDirs.has(this) && isSyncableFileSegment(name)) {
        const res = await fetch(apiUrl(`api/files/${encodeDesignApiPath(name)}`), {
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
      const relPath = await resolveOpfsHandlePath(this);
      const stream = await origCreateWritable.call(this, options);
      if (relPath) {
        beginActiveWrite(relPath);
        trackedStreams.set(stream, { handle: this, name: relPath });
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
        completedOpfsUploads++;
        const manifest = loadManifest();
        manifest[info.name] = reply.sha256;
        saveManifest(manifest);
        activeBaseNameToRelPath.set(info.handle.name, info.name);

        const oldToReplace = pendingReplaceOldName.get(info.handle);
        if (oldToReplace) {
          pendingReplaceOldName.delete(info.handle);
          if (oldToReplace !== info.name && isSyncableDesignPath(oldToReplace)) {
            try {
              const delRes = await fetch(apiUrl(`api/files/${encodeDesignApiPath(oldToReplace)}`), {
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
            `Saved "${info.name}". Newer server changes from another device were preserved as "${reply.conflictCopy}".`,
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
      if (SOLIDCRAFT_PREFS_KEYS.has(key)) {
        trackDiskIdsFromPrefs(strVal);
      }
      if (!areSyncedPrefValuesEqual(key, prev, strVal)) {
        schedulePrefsPush();
      }
      return;
    }

    if (!hasOpfs && key.startsWith(LOCAL_FILE_PREFIX)) {
      const name = key.slice(LOCAL_FILE_PREFIX.length);
      if (isSyncableFileSegment(name) && prev !== strVal) {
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
      if (isSyncableFileSegment(name) && prev !== null) {
        beginActiveWrite(name);
        void fetch(apiUrl(`api/files/${encodeDesignApiPath(name)}`), { method: "DELETE" })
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

function triggerLiveSubfolderOpen(targetName) {
  const canvas = document.getElementById("solidcraft_canvas");
  if (!canvas || typeof window.showOpenFilePicker !== "function") {
    return false;
  }
  pendingAutoPickOpenRelPath = targetName;
  if (pendingAutoPickTimer !== null) {
    clearTimeout(pendingAutoPickTimer);
  }
  pendingAutoPickTimer = setTimeout(() => {
    pendingAutoPickTimer = null;
    if (pendingAutoPickOpenRelPath === targetName) {
      pendingAutoPickOpenRelPath = null;
      lastDialogDir = splitRelPath(targetName).dir;
      showToast(`Press Ctrl+O and select "${targetName}" to open it.`, 8000);
    }
  }, 450);

  try {
    canvas.focus();
  } catch {}
  const isMac = /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent || "");
  for (const type of ["keydown", "keyup"]) {
    canvas.dispatchEvent(
      new KeyboardEvent(type, {
        key: "o",
        code: "KeyO",
        keyCode: 79,
        which: 79,
        ctrlKey: !isMac,
        metaKey: isMac,
        bubbles: true,
        cancelable: true,
      })
    );
  }
  return true;
}

let pollInFlight = false;
async function checkForRemoteUpdates() {
  if (!bootstrapDone || pollInFlight) return;
  pollInFlight = true;
  try {
    const state = await fetchStateWithTimeout(4000);
    checkServerUiVersion(state);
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
        if (!entry) continue;
        if (hasOpfs ? isSyncableDesignPath(entry.name) : !entry.name.includes("/") && isSyncableFileSegment(entry.name)) {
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
        const shouldPullNow =
          !name.includes("/") || (dir && (Object.prototype.hasOwnProperty.call(manifest, name) || (await hasOpfsFileRaw(dir, name))));
        if (!shouldPullNow) {
          serverShas.set(name, sha);
          updatedFiles.push(name);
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
          manifestChanged = true;
        }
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
          if (targetName.includes("/") && hasOpfs && window.isSecureContext) {
            if (triggerLiveSubfolderOpen(targetName)) {
              return true;
            }
          }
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
    if (val && isSyncableDesignPath(val) && DESIGN_EXT_RE.test(val)) {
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

    if (targetName.includes("/")) {
      triggerLiveSubfolderOpen(targetName);
      return;
    }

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

function computeDirSet(files, serverDirs) {
  const dirs = new Set();
  const addAncestors = (relDir) => {
    let cur = relDir;
    while (cur) {
      if (isValidDirPath(cur)) {
        dirs.add(cur);
      }
      cur = splitRelPath(cur).dir;
    }
  };
  if (Array.isArray(serverDirs)) {
    for (const d of serverDirs) {
      if (typeof d === "string" && isValidDirPath(d)) {
        addAncestors(d);
      }
    }
  }
  if (Array.isArray(files)) {
    for (const f of files) {
      if (f && typeof f.name === "string" && f.name.includes("/")) {
        addAncestors(splitRelPath(f.name).dir);
      }
    }
  }
  return Array.from(dirs).sort((a, b) => a.toLowerCase().localeCompare(b.toLowerCase()) || a.localeCompare(b));
}

async function fetchServerFileList() {
  try {
    const state = await fetchStateWithTimeout(DIALOG_STATE_TIMEOUT_MS);
    checkServerUiVersion(state);
    await reconcilePrefsOnConnect(state.prefs, true);
    const files = Array.isArray(state.files) ? state.files.filter((f) => f && isSyncableDesignPath(f.name)) : [];
    const dirs = computeDirSet(files, Array.isArray(state.dirs) ? state.dirs : []);
    return { files, dirs, offline: false };
  } catch {
    const fallback = [];
    let dirs = [];
    if (hasOpfs) {
      try {
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        const { localFiles, localDirs } = await scanLocalOpfsFiles(dir);
        for (const [relPath, info] of localFiles.entries()) {
          fallback.push({
            name: relPath,
            size: info.file ? info.file.size : 0,
            sha256: serverShas.get(relPath) || info.sha || "",
            mtimeMs: info.file && info.file.lastModified ? info.file.lastModified : 0,
          });
        }
        dirs = computeDirSet(fallback, Array.from(localDirs));
      } catch {}
    }
    return { files: fallback, dirs, offline: true };
  }
}

function ensureUniqueServerName(candidate, existingSet) {
  if (!existingSet.has(candidate)) return candidate;
  const { dir, base } = splitRelPath(candidate);
  const { stem, ext } = splitFilename(base);
  for (let i = 2; i < 1000; i++) {
    const next = joinRelPath(dir, `${stem} (${i})${ext}`);
    if (!existingSet.has(next)) return next;
  }
  return joinRelPath(dir, `${stem} (${Date.now()})${ext}`);
}

function resolveDialogSavePath(currentDir, rawInput, defaultExt) {
  let raw = String(rawInput || "").trim().replace(/\\/g, "/");
  if (!raw) return "";
  let baseDir = currentDir || "";
  if (raw.startsWith("/")) {
    baseDir = "";
    raw = raw.replace(/^\/+/, "");
  }
  if (!raw || raw.endsWith("/")) return "";
  const segs = raw.split("/").map((s) => s.trim());
  if (segs.some((s) => s.length === 0)) return "";
  const leaf = normalizeSaveFilename(segs[segs.length - 1], defaultExt);
  if (!leaf) return "";
  segs[segs.length - 1] = leaf;
  return joinRelPath(baseDir, segs.join("/"));
}

function resolveDialogRenamePath(fromRelPath, rawInput) {
  let raw = String(rawInput || "").trim().replace(/\\/g, "/");
  if (!raw) return "";
  const { dir: origDir, base: origBase } = splitRelPath(fromRelPath);
  if (raw.startsWith("/")) {
    raw = raw.replace(/^\/+/, "");
    if (!raw || raw.endsWith("/")) return "";
    const segs = raw.split("/").map((s) => s.trim());
    if (segs.some((s) => s.length === 0)) return "";
    const leaf = normalizeRenameFilename(segs[segs.length - 1], origBase);
    if (!leaf) return "";
    segs[segs.length - 1] = leaf;
    return segs.join("/");
  }
  if (raw.includes("/")) {
    if (raw.endsWith("/")) return "";
    const segs = raw.split("/").map((s) => s.trim());
    if (segs.some((s) => s.length === 0)) return "";
    const leaf = normalizeRenameFilename(segs[segs.length - 1], origBase);
    if (!leaf) return "";
    segs[segs.length - 1] = leaf;
    return joinRelPath(origDir, segs.join("/"));
  }
  const leaf = normalizeRenameFilename(raw, origBase);
  return leaf ? joinRelPath(origDir, leaf) : "";
}

function normalizeMkdirInput(currentDir, rawInput) {
  let raw = String(rawInput || "").trim().replace(/\\/g, "/");
  if (!raw) return "";
  let baseDir = currentDir || "";
  if (raw.startsWith("/")) {
    baseDir = "";
    raw = raw.replace(/^\/+/, "");
  }
  raw = raw.replace(/\/+$/, "");
  if (!raw) return "";
  const segs = raw.split("/").map((s) => s.trim());
  if (segs.some((s) => s.length === 0)) return "";
  return joinRelPath(baseDir, segs.join("/"));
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
      width: min(720px, 100%);
      max-height: min(86vh, 680px);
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
    .sc-fd-nav {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 10px;
      padding: 8px 18px;
      background: rgba(255, 255, 255, 0.03);
      border-bottom: 1px solid rgba(255, 255, 255, 0.08);
    }
    :root[data-tone="light"] .sc-fd-nav {
      background: rgba(0, 0, 0, 0.025);
      border-bottom-color: rgba(0, 0, 0, 0.08);
    }
    .sc-fd-breadcrumbs {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 2px;
      flex: 1;
      min-width: 0;
    }
    .sc-fd-crumb {
      border: none;
      background: transparent;
      color: inherit;
      padding: 3px 6px;
      border-radius: 5px;
      font: inherit;
      font-size: 12px;
      font-weight: 500;
      opacity: 0.82;
      cursor: pointer;
      max-width: 220px;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .sc-fd-crumb:hover {
      opacity: 1;
      background: rgba(255, 255, 255, 0.09);
    }
    :root[data-tone="light"] .sc-fd-crumb:hover {
      background: rgba(0, 0, 0, 0.06);
    }
    .sc-fd-crumb.sc-fd-crumb-active {
      opacity: 1;
      font-weight: 600;
      background: rgba(59, 130, 246, 0.16);
    }
    .sc-fd-crumb-sep {
      opacity: 0.45;
      font-size: 12px;
      user-select: none;
      padding: 0 1px;
    }
    .sc-fd-mkdir-bar {
      display: flex;
      align-items: center;
      gap: 8px;
      padding: 9px 18px;
      background: rgba(59, 130, 246, 0.08);
      border-bottom: 1px solid rgba(59, 130, 246, 0.24);
    }
    .sc-fd-mkdir-bar[hidden] {
      display: none !important;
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
    .sc-fd-folder-icon {
      flex-shrink: 0;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 24px;
      height: 24px;
      border-radius: 6px;
      background: rgba(245, 158, 11, 0.16);
      color: #fbbf24;
      font-size: 13px;
    }
    :root[data-tone="light"] .sc-fd-folder-icon {
      background: rgba(217, 119, 6, 0.12);
      color: #b45309;
    }
    .sc-fd-folder-chevron {
      opacity: 0.55;
      font-size: 15px;
      padding: 0 4px;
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
    ? normalizeSaveFilename(splitRelPath(rawSuggested).base || `Untitled${defaultExt}`, defaultExt)
    : "";

  const activeKnownRel = isSave && rawSuggested ? activeBaseNameToRelPath.get(initialSaveName) : null;
  let initialDir = "";
  if (typeof options.initialDir === "string" && isValidDirPath(options.initialDir)) {
    initialDir = options.initialDir;
  } else if (activeKnownRel && splitRelPath(activeKnownRel).base === initialSaveName) {
    initialDir = splitRelPath(activeKnownRel).dir;
  } else if (lastDialogDir && isValidDirPath(lastDialogDir)) {
    initialDir = lastDialogDir;
  }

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
    panel.dataset.syncVersion = CLIENT_SYNC_VERSION;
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
    let allDirs = [];
    let dirSet = new Set();
    let existingMap = new Map();
    let currentDir = initialDir;
    let offlineMode = false;
    let loadingList = true;
    let sortMode = "newest"; // "newest" | "name"
    let filterText = "";
    let selectedName = null;
    let confirmedOverwriteName = null;
    let editingRenameFrom = null;
    let pendingDeleteConfirm = null;
    let showMkdirBar = false;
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
    let replaceText = null;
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
      replaceText = document.createElement("span");
      replaceText.textContent = `Also remove old "${initialSaveName}" after saving (move/rename)`;
      replaceRow.append(replaceCheckbox, replaceText);
      saveSec.appendChild(replaceRow);

      panel.appendChild(saveSec);
    }

    // Folder breadcrumb & + New Folder bar
    const navBar = document.createElement("div");
    navBar.className = "sc-fd-nav";
    const breadcrumbsEl = document.createElement("div");
    breadcrumbsEl.className = "sc-fd-breadcrumbs";
    breadcrumbsEl.id = "sc-dialog-breadcrumbs";

    const mkdirToggleBtn = document.createElement("button");
    mkdirToggleBtn.type = "button";
    mkdirToggleBtn.id = "sc-dialog-mkdir-btn";
    mkdirToggleBtn.className = "sc-fd-btn sc-fd-btn-sm";
    mkdirToggleBtn.textContent = "+ New Folder";

    navBar.append(breadcrumbsEl, mkdirToggleBtn);
    panel.appendChild(navBar);

    // Inline New Folder creation bar
    const mkdirRow = document.createElement("div");
    mkdirRow.id = "sc-dialog-mkdir-row";
    mkdirRow.className = "sc-fd-mkdir-bar";
    mkdirRow.hidden = true;
    const mkdirLabel = document.createElement("label");
    mkdirLabel.className = "sc-fd-label";
    mkdirLabel.htmlFor = "sc-dialog-mkdir-input";
    mkdirLabel.textContent = "New folder";
    const mkdirInput = document.createElement("input");
    mkdirInput.id = "sc-dialog-mkdir-input";
    mkdirInput.type = "text";
    mkdirInput.className = "sc-fd-input";
    mkdirInput.placeholder = "Folder name (or Subfolder/Nested)";
    mkdirInput.autocomplete = "off";
    mkdirInput.spellcheck = false;
    const mkdirSubmitBtn = document.createElement("button");
    mkdirSubmitBtn.type = "button";
    mkdirSubmitBtn.id = "sc-dialog-mkdir-submit";
    mkdirSubmitBtn.className = "sc-fd-btn sc-fd-btn-sm sc-fd-btn-primary";
    mkdirSubmitBtn.textContent = "Create";
    const mkdirCancelBtn = document.createElement("button");
    mkdirCancelBtn.type = "button";
    mkdirCancelBtn.id = "sc-dialog-mkdir-cancel";
    mkdirCancelBtn.className = "sc-fd-btn sc-fd-btn-sm";
    mkdirCancelBtn.textContent = "Cancel";
    mkdirRow.append(mkdirLabel, mkdirInput, mkdirSubmitBtn, mkdirCancelBtn);
    panel.appendChild(mkdirRow);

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
    searchInput.placeholder = "Filter files & folders…";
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

    function getInitialReplaceRelPath() {
      if (!isSave || !initialSaveName) return null;
      if (activeKnownRel && existingMap.has(activeKnownRel)) return activeKnownRel;
      const inCur = joinRelPath(currentDir, initialSaveName);
      if (existingMap.has(inCur)) return inCur;
      if (existingMap.has(initialSaveName)) return initialSaveName;
      return null;
    }

    function renderBreadcrumbs() {
      breadcrumbsEl.textContent = "";
      subEl.textContent = currentDir ? `/data/designs/${currentDir}` : "/data/designs";

      const makeCrumb = (label, dirPath, isActive) => {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "sc-fd-crumb";
        if (isActive) btn.classList.add("sc-fd-crumb-active");
        btn.dataset.dir = dirPath;
        btn.textContent = label;
        btn.title = dirPath ? `/data/designs/${dirPath}` : "/data/designs";
        btn.addEventListener("click", () => {
          navigateToDir(dirPath);
        });
        return btn;
      };

      breadcrumbsEl.appendChild(makeCrumb("/data/designs", "", currentDir === ""));
      if (currentDir) {
        const segs = currentDir.split("/");
        let prefix = "";
        for (let i = 0; i < segs.length; i++) {
          const sep = document.createElement("span");
          sep.className = "sc-fd-crumb-sep";
          sep.textContent = "›";
          breadcrumbsEl.appendChild(sep);
          prefix = prefix ? `${prefix}/${segs[i]}` : segs[i];
          breadcrumbsEl.appendChild(makeCrumb(segs[i], prefix, i === segs.length - 1));
        }
      }

      mkdirToggleBtn.disabled = busy || offlineMode;
      mkdirToggleBtn.title = offlineMode ? "Folder creation requires server connection" : "";
    }

    function navigateToDir(nextDir) {
      if (busy) return;
      currentDir = nextDir || "";
      lastDialogDir = currentDir;
      selectedName = null;
      confirmedOverwriteName = null;
      editingRenameFrom = null;
      pendingDeleteConfirm = null;
      showAlert("");
      if (filterText.trim() !== "") {
        searchInput.value = "";
        filterText = "";
      }
      renderBreadcrumbs();
      renderList();
      updateSaveControls();
      updateOpenControls();
    }

    function updateSaveControls() {
      if (!isSave || !filenameInput) return;
      const targetRelPath = resolveDialogSavePath(currentDir, filenameInput.value, defaultExt);
      if (confirmedOverwriteName && targetRelPath !== confirmedOverwriteName) {
        confirmedOverwriteName = null;
        showAlert("");
      }
      const isConfirm = Boolean(confirmedOverwriteName && targetRelPath === confirmedOverwriteName);
      submitBtn.textContent = isConfirm ? "Overwrite" : "Save";
      submitBtn.classList.toggle("sc-fd-btn-danger", isConfirm);
      submitBtn.classList.toggle("sc-fd-btn-primary", !isConfirm);
      submitBtn.disabled = busy || loadingList || !targetRelPath;

      if (replaceRow && replaceCheckbox && replaceText) {
        const replaceRel = getInitialReplaceRelPath();
        const showReplace = Boolean(replaceRel && targetRelPath && targetRelPath !== replaceRel);
        if (showReplace) {
          replaceText.textContent = `Also remove old "${replaceRel}" after saving (move/rename)`;
        }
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

    function closeMkdirBar() {
      showMkdirBar = false;
      mkdirRow.hidden = true;
      mkdirInput.value = "";
    }

    function onDocKeydown(ev) {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        if (showMkdirBar) {
          closeMkdirBar();
          if (isSave && filenameInput) filenameInput.focus();
          else searchInput.focus();
          return;
        }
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

    async function createNewFolder() {
      if (busy || offlineMode) return;
      const relDir = normalizeMkdirInput(currentDir, mkdirInput.value);
      if (!relDir || !isValidDirPath(relDir)) {
        showAlert("Enter a valid folder name (no leading dot, backslashes, or reserved names).");
        return;
      }
      busy = true;
      showAlert("");
      renderBreadcrumbs();
      updateSaveControls();
      updateOpenControls();
      try {
        const res = await fetch(apiUrl("api/mkdir"), {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ path: relDir }),
        });
        if (!res.ok) {
          const txt = await res.text().catch(() => "");
          showAlert(`Could not create folder (${txt.trim() || `HTTP ${res.status}`}).`);
          return;
        }
        const data = await res.json();
        const createdDir = data && typeof data.path === "string" ? data.path : relDir;
        closeMkdirBar();
        currentDir = createdDir;
        lastDialogDir = createdDir;
        await reloadFileList();
        if (isSave && filenameInput) {
          filenameInput.focus();
        } else {
          searchInput.focus();
        }
      } catch (err) {
        showAlert(`Could not create folder: ${err && err.message ? err.message : err}`);
      } finally {
        busy = false;
        renderBreadcrumbs();
        updateSaveControls();
        updateOpenControls();
      }
    }

    async function performRename(fromRelPath, rawNewName) {
      const targetRelPath = resolveDialogRenamePath(fromRelPath, rawNewName);
      if (!targetRelPath || !isSyncableDesignPath(targetRelPath)) {
        showAlert("Enter a valid file name (no backslashes, leading dot, or reserved suffixes).");
        return;
      }
      if (targetRelPath === fromRelPath) {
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
          body: JSON.stringify({ from: fromRelPath, to: targetRelPath, overwrite: false }),
        });
        if (res.status === 409) {
          showAlert(`Cannot rename: "${targetRelPath}" already exists.`);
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
        let hadLocalOpfs = false;
        try {
          const fh = await getOpfsFileHandleRaw(dir, fromRelPath, false);
          const f = await fh.getFile();
          bytes = new Uint8Array(await f.arrayBuffer());
          hadLocalOpfs = true;
        } catch {}

        const manifest = loadManifest();
        let actualSha = rn.sha256 || "";
        if (hadLocalOpfs && bytes) {
          await writeOpfsRaw(dir, rn.to, bytes);
          await removeOpfsRaw(dir, fromRelPath);
          actualSha = actualSha || (await sha256Hex(bytes));
          manifest[rn.to] = actualSha;
        } else if (!rn.to.includes("/")) {
          const pulled = await fetchDesignBytes(rn.to);
          await writeOpfsRaw(dir, rn.to, pulled);
          actualSha = actualSha || (await sha256Hex(pulled));
          manifest[rn.to] = actualSha;
        } else {
          delete manifest[rn.to];
        }
        delete manifest[fromRelPath];
        saveManifest(manifest);

        serverShas.delete(fromRelPath);
        if (actualSha) {
          serverShas.set(rn.to, actualSha);
        }
        rewriteRecentDesignInLocalPrefs(fromRelPath, rn.to);

        if (selectedName === fromRelPath) {
          selectedName = rn.to;
        }
        if (isSave && filenameInput && filenameInput.value.trim() === splitRelPath(fromRelPath).base) {
          filenameInput.value = splitRelPath(rn.to).base;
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

    async function performDelete(relPath) {
      busy = true;
      showAlert("");
      updateSaveControls();
      updateOpenControls();
      try {
        const res = await fetch(apiUrl(`api/files/${encodeDesignApiPath(relPath)}`), {
          method: "DELETE",
        });
        if (!res.ok) {
          const txt = await res.text().catch(() => "");
          showAlert(`Delete failed (${txt.trim() || `HTTP ${res.status}`}).`);
          return;
        }
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        await removeOpfsRaw(dir, relPath);
        serverShas.delete(relPath);
        const manifest = loadManifest();
        delete manifest[relPath];
        saveManifest(manifest);
        rewriteRecentDesignInLocalPrefs(relPath, null);

        if (selectedName === relPath) {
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
      if (!isSave || !filenameInput || busy || loadingList) return;
      const finalRelPath = resolveDialogSavePath(currentDir, filenameInput.value, defaultExt);
      if (!finalRelPath || !isSyncableDesignPath(finalRelPath)) {
        showAlert("Invalid file or folder path. Avoid backslashes, leading dots, and reserved extensions (.bak, .tmp, .crswap).");
        return;
      }

      const existing = existingMap.get(finalRelPath);
      if (existing && confirmedOverwriteName !== finalRelPath) {
        confirmedOverwriteName = finalRelPath;
        showAlert(
          `"${finalRelPath}" already exists on the server. Click Overwrite (or press Enter again) to replace it — the previous version is kept in server backups.`,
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
          serverShas.set(finalRelPath, existing.sha256);
        }
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);
        const handle = await getOpfsFileHandleRaw(dir, finalRelPath, true);
        rootFileHandles.set(handle, finalRelPath);
        rememberPickedPath(handle.name, finalRelPath);
        const replaceRel = getInitialReplaceRelPath();
        if (replaceCheckbox && replaceCheckbox.checked && replaceRel && replaceRel !== finalRelPath) {
          pendingReplaceOldName.set(handle, replaceRel);
        }
        cleanupAndFinish(() => resolve(handle));
      } catch (err) {
        busy = false;
        showAlert(`Could not prepare "${finalRelPath}": ${err && err.message ? err.message : err}`);
        updateSaveControls();
      }
    }

    async function submitOpen(overrideRelPath) {
      if (isSave || busy) return;
      const relPath = overrideRelPath || selectedName;
      const entry = relPath ? existingMap.get(relPath) : null;
      if (!entry) return;

      busy = true;
      showAlert("");
      updateOpenControls();
      try {
        const dir = await origGetDirectory.call(navigator.storage);
        rootDirs.add(dir);

        let needDownload = true;
        try {
          const existingHandle = await getOpfsFileHandleRaw(dir, entry.name, false);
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

        const handle = await getOpfsFileHandleRaw(dir, entry.name, false);
        rootFileHandles.set(handle, entry.name);
        rememberPickedPath(handle.name, entry.name);
        cleanupAndFinish(() => resolve([handle]));
      } catch (err) {
        busy = false;
        showAlert(`Could not open "${relPath}": ${err && err.message ? err.message : err}`);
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
        const desiredRel = joinRelPath(currentDir, safeName);

        if (isSyncableDesignPath(desiredRel) && (DESIGN_EXT_RE.test(safeName) || safeName.toLowerCase().endsWith(".json"))) {
          const targetRelPath = ensureUniqueServerName(desiredRel, new Set(existingMap.keys()));
          await writeOpfsRaw(dir, targetRelPath, bytes);
          const reply = await uploadDesignBytes(targetRelPath, bytes, "");
          serverShas.set(targetRelPath, reply.sha256);
          const manifest = loadManifest();
          manifest[targetRelPath] = reply.sha256;
          saveManifest(manifest);
          const handle = await getOpfsFileHandleRaw(dir, targetRelPath, false);
          rootFileHandles.set(handle, targetRelPath);
          rememberPickedPath(handle.name, targetRelPath);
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

    function summarizeFolderCounts(folderRelPath) {
      const prefix = `${folderRelPath}/`;
      let subFolders = 0;
      let filesCount = 0;
      for (const d of allDirs) {
        if (d.startsWith(prefix)) subFolders++;
      }
      for (const f of allFiles) {
        if (f.name.startsWith(prefix)) filesCount++;
      }
      const parts = [];
      if (filesCount > 0) parts.push(`${filesCount} ${filesCount === 1 ? "file" : "files"}`);
      if (subFolders > 0) parts.push(`${subFolders} ${subFolders === 1 ? "folder" : "folders"}`);
      return parts.length > 0 ? parts.join(" · ") : "Empty folder";
    }

    function appendFolderRow(folderRelPath, labelText, metaText, isParentRow = false) {
      const row = document.createElement("div");
      row.className = "sc-fd-item sc-fd-folder";
      if (isParentRow) {
        row.classList.add("sc-fd-parent");
      }
      row.dataset.folder = folderRelPath;

      const icon = document.createElement("span");
      icon.className = "sc-fd-folder-icon";
      icon.textContent = isParentRow ? "↩" : "📁";

      const main = document.createElement("div");
      main.className = "sc-fd-item-main";
      const nameEl = document.createElement("div");
      nameEl.className = "sc-fd-item-name";
      nameEl.textContent = labelText;
      const metaEl = document.createElement("div");
      metaEl.className = "sc-fd-item-meta";
      metaEl.textContent = metaText;
      main.append(nameEl, metaEl);

      const chevron = document.createElement("span");
      chevron.className = "sc-fd-folder-chevron";
      chevron.textContent = isParentRow ? "Up" : "›";

      row.addEventListener("click", () => {
        navigateToDir(folderRelPath);
      });

      row.append(icon, main, chevron);
      listEl.appendChild(row);
    }

    function sortFilesList(list) {
      list.sort((a, b) => {
        if (sortMode === "name") {
          const ba = splitRelPath(a.name).base.toLowerCase();
          const bb = splitRelPath(b.name).base.toLowerCase();
          if (ba !== bb) return ba.localeCompare(bb);
          return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
        }
        if ((b.mtimeMs || 0) !== (a.mtimeMs || 0)) {
          return (b.mtimeMs || 0) - (a.mtimeMs || 0);
        }
        return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
      });
    }

    function renderList() {
      listEl.textContent = "";
      const needle = filterText.trim().toLowerCase();

      let visibleFolders = [];
      let visibleFiles = [];

      if (needle) {
        visibleFolders = allDirs.filter((d) => d.toLowerCase().includes(needle));
        visibleFolders.sort((a, b) => a.toLowerCase().localeCompare(b.toLowerCase()));
        visibleFiles = allFiles.filter((f) => f.name.toLowerCase().includes(needle));
        sortFilesList(visibleFiles);
      } else {
        visibleFolders = allDirs.filter((d) => splitRelPath(d).dir === currentDir);
        visibleFolders.sort((a, b) => a.toLowerCase().localeCompare(b.toLowerCase()));
        visibleFiles = allFiles.filter((f) => splitRelPath(f.name).dir === currentDir);
        sortFilesList(visibleFiles);

        if (currentDir !== "") {
          const parentRel = splitRelPath(currentDir).dir;
          appendFolderRow(parentRel, "..", parentRel ? `Up to ${parentRel}` : "Up to /data/designs", true);
        }
      }

      if (visibleFolders.length === 0 && visibleFiles.length === 0) {
        const empty = document.createElement("div");
        empty.className = "sc-fd-empty";
        empty.textContent =
          loadingList && allFiles.length === 0 && allDirs.length === 0
            ? "Loading server files & folders…"
            : needle
              ? `No server files or folders match "${filterText.trim()}".`
              : offlineMode
                ? currentDir
                  ? `No cached files in "${currentDir}" offline.`
                  : "Offline (showing cached OPFS files)."
                : currentDir
                  ? `Folder "${currentDir}" is empty.`
                  : "No saved designs on the server yet.";
        listEl.appendChild(empty);
        return;
      }

      for (const folderRelPath of visibleFolders) {
        const label = needle ? folderRelPath : splitRelPath(folderRelPath).base;
        const meta = summarizeFolderCounts(folderRelPath);
        appendFolderRow(folderRelPath, label, meta, false);
      }

      for (const entry of visibleFiles) {
        const { dir: fileDir, base: fileBase } = splitRelPath(entry.name);
        const row = document.createElement("div");
        row.className = "sc-fd-item";
        row.dataset.filename = entry.name;
        row.dataset.basename = fileBase;
        const isSelected = !isSave && selectedName === entry.name;
        if (isSelected) {
          row.classList.add("sc-fd-selected");
        }

        if (editingRenameFrom === entry.name) {
          const renameInput = document.createElement("input");
          renameInput.type = "text";
          renameInput.className = "sc-fd-input sc-fd-rename-input";
          renameInput.value = fileBase;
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
              const stemLen = splitFilename(fileBase).stem.length;
              renameInput.setSelectionRange(0, stemLen);
            }
          }, 0);
          continue;
        }

        const main = document.createElement("div");
        main.className = "sc-fd-item-main";
        const nameEl = document.createElement("div");
        nameEl.className = "sc-fd-item-name";
        nameEl.textContent = fileBase;
        const metaEl = document.createElement("div");
        metaEl.className = "sc-fd-item-meta";
        const mtimeStr = formatMtime(entry.mtimeMs);
        const sizeTime = mtimeStr ? `${formatBytes(entry.size)} · ${mtimeStr}` : formatBytes(entry.size);
        metaEl.textContent = needle && fileDir ? `${fileDir} · ${sizeTime}` : sizeTime;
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
          dlLink.href = apiUrl(`api/files/${encodeDesignApiPath(entry.name)}`);
          dlLink.setAttribute("download", fileBase);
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
            if (fileDir !== currentDir) {
              currentDir = fileDir;
              lastDialogDir = fileDir;
              if (filterText.trim() !== "") {
                searchInput.value = "";
                filterText = "";
              }
              renderBreadcrumbs();
              renderList();
            }
            filenameInput.value = fileBase;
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
      const { files, dirs, offline } = await fetchServerFileList();
      if (closed) return;
      loadingList = false;
      allFiles = files;
      allDirs = dirs;
      dirSet = new Set(dirs);
      offlineMode = offline;
      existingMap = new Map(files.map((f) => [f.name, f]));
      if (currentDir && !dirSet.has(currentDir)) {
        currentDir = "";
        lastDialogDir = "";
      }
      if (offline) {
        showAlert("Server unreachable — showing locally cached OPFS files.", true);
      } else if (serverUiOutdated) {
        showAlert("A newer SolidCraft web UI is available on the server — click Update UI (or press Ctrl+Shift+R) to reload.", true);
      }
      renderBreadcrumbs();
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

    mkdirToggleBtn.addEventListener("click", () => {
      if (busy || offlineMode) return;
      showMkdirBar = !showMkdirBar;
      mkdirRow.hidden = !showMkdirBar;
      if (showMkdirBar) {
        mkdirInput.value = "";
        mkdirInput.focus();
      }
    });

    mkdirCancelBtn.addEventListener("click", () => {
      closeMkdirBar();
      if (isSave && filenameInput) filenameInput.focus();
      else searchInput.focus();
    });

    mkdirSubmitBtn.addEventListener("click", () => {
      void createNewFolder();
    });

    mkdirInput.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter") {
        ev.preventDefault();
        void createNewFolder();
      } else if (ev.key === "Escape") {
        ev.preventDefault();
        closeMkdirBar();
        if (isSave && filenameInput) filenameInput.focus();
        else searchInput.focus();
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
    renderBreadcrumbs();
    renderList();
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
  if (pendingAutoPickOpenRelPath) {
    const targetRelPath = pendingAutoPickOpenRelPath;
    pendingAutoPickOpenRelPath = null;
    if (pendingAutoPickTimer !== null) {
      clearTimeout(pendingAutoPickTimer);
      pendingAutoPickTimer = null;
    }
    try {
      const dir = await origGetDirectory.call(navigator.storage);
      rootDirs.add(dir);
      const bytes = await fetchDesignBytes(targetRelPath);
      await writeOpfsRaw(dir, targetRelPath, bytes);
      const actualSha = await sha256Hex(bytes);
      serverShas.set(targetRelPath, actualSha);
      const manifest = loadManifest();
      manifest[targetRelPath] = actualSha;
      saveManifest(manifest);
      const handle = await getOpfsFileHandleRaw(dir, targetRelPath, false);
      rootFileHandles.set(handle, targetRelPath);
      rememberPickedPath(handle.name, targetRelPath);
      return [handle];
    } catch (err) {
      console.warn(`[solidcraft-sync] auto-open for ${targetRelPath} failed, showing dialog:`, err);
      lastDialogDir = splitRelPath(targetRelPath).dir;
    }
  }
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

let mcpControlInFlight = 0;
let mcpRafPumpInstalled = false;
const mcpPendingRafs = new Map();
let mcpNextRafId = 1;
let mcpDownloadCaptureInstalled = false;
const mcpBlobUrlMap = new Map();
const mcpCapturedDownloads = new Map();
const mcpDownloadWaiters = new Map();

function kickBackgroundRafPump() {
  if (typeof document === "undefined" || document.visibilityState !== "hidden") return;
  for (const [, entry] of mcpPendingRafs.entries()) {
    if (!entry.fired && entry.timerId === null) {
      entry.timerId = setTimeout(() => entry.run(performance.now()), 16);
    }
  }
}

function installBackgroundRafPump() {
  if (mcpRafPumpInstalled || typeof window === "undefined" || typeof window.requestAnimationFrame !== "function") {
    return;
  }
  mcpRafPumpInstalled = true;
  const origRAF = window.requestAnimationFrame.bind(window);
  const origCAF = typeof window.cancelAnimationFrame === "function" ? window.cancelAnimationFrame.bind(window) : () => {};

  window.requestAnimationFrame = function wrappedRAF(callback) {
    const vid = mcpNextRafId++;
    const entry = {
      nativeId: null,
      timerId: null,
      fired: false,
      run(ts) {
        if (entry.fired) return;
        entry.fired = true;
        mcpPendingRafs.delete(vid);
        if (entry.nativeId !== null) {
          try {
            origCAF(entry.nativeId);
          } catch {}
          entry.nativeId = null;
        }
        if (entry.timerId !== null) {
          clearTimeout(entry.timerId);
          entry.timerId = null;
        }
        callback(ts);
      },
    };
    mcpPendingRafs.set(vid, entry);
    entry.nativeId = origRAF((ts) => entry.run(ts));
    if (mcpControlInFlight > 0 && typeof document !== "undefined" && document.visibilityState === "hidden") {
      entry.timerId = setTimeout(() => entry.run(performance.now()), 16);
    }
    return vid;
  };

  window.cancelAnimationFrame = function wrappedCAF(vid) {
    const entry = mcpPendingRafs.get(vid);
    if (!entry) {
      try {
        origCAF(vid);
      } catch {}
      return;
    }
    entry.fired = true;
    mcpPendingRafs.delete(vid);
    if (entry.nativeId !== null) {
      try {
        origCAF(entry.nativeId);
      } catch {}
      entry.nativeId = null;
    }
    if (entry.timerId !== null) {
      clearTimeout(entry.timerId);
      entry.timerId = null;
    }
  };
}

function pruneCapturedDownloads() {
  const cutoff = Date.now() - 60000;
  for (const [k, entry] of mcpCapturedDownloads.entries()) {
    if (entry.ts < cutoff) {
      mcpCapturedDownloads.delete(k);
    }
  }
}

function installMcpDownloadCapture() {
  if (mcpDownloadCaptureInstalled || typeof window === "undefined") {
    return;
  }
  mcpDownloadCaptureInstalled = true;

  if (typeof URL !== "undefined" && typeof URL.createObjectURL === "function") {
    const origCreate = URL.createObjectURL.bind(URL);
    const origRevoke = typeof URL.revokeObjectURL === "function" ? URL.revokeObjectURL.bind(URL) : () => {};

    URL.createObjectURL = function wrappedCreateObjectURL(obj) {
      const url = origCreate(obj);
      if (obj && typeof Blob !== "undefined" && obj instanceof Blob) {
        const timer = setTimeout(() => {
          mcpBlobUrlMap.delete(url);
        }, 30000);
        mcpBlobUrlMap.set(url, { blob: obj, timer, revoked: false });
      }
      return url;
    };

    URL.revokeObjectURL = function wrappedRevokeObjectURL(url) {
      const rec = mcpBlobUrlMap.get(url);
      if (!rec) {
        origRevoke(url);
        return;
      }
      if (!rec.revoked) {
        rec.revoked = true;
        clearTimeout(rec.timer);
        rec.timer = setTimeout(() => {
          mcpBlobUrlMap.delete(url);
          origRevoke(url);
        }, 30000);
      }
    };
  }

  if (typeof HTMLAnchorElement !== "undefined" && HTMLAnchorElement.prototype && typeof HTMLAnchorElement.prototype.click === "function") {
    const origClick = HTMLAnchorElement.prototype.click;
    HTMLAnchorElement.prototype.click = function wrappedAnchorClick() {
      const dlName = this.getAttribute("download") || this.download || "";
      if (typeof dlName === "string" && dlName.startsWith("__mcp_bridge_")) {
        const rec = mcpBlobUrlMap.get(this.href);
        if (rec && rec.blob) {
          void rec.blob
            .arrayBuffer()
            .then((buf) => {
              const bytes = new Uint8Array(buf);
              const waiter = mcpDownloadWaiters.get(dlName);
              if (waiter) {
                mcpDownloadWaiters.delete(dlName);
                clearTimeout(waiter.timer);
                waiter.resolve(bytes);
              } else {
                pruneCapturedDownloads();
                mcpCapturedDownloads.set(dlName, { bytes, ts: Date.now() });
              }
            })
            .catch((err) => {
              const waiter = mcpDownloadWaiters.get(dlName);
              if (waiter) {
                mcpDownloadWaiters.delete(dlName);
                clearTimeout(waiter.timer);
                waiter.reject(err);
              }
            });
          return;
        }
      }
      return origClick.apply(this, arguments);
    };
  }
}

function waitForMcpDownload(name, timeoutMs) {
  const existing = mcpCapturedDownloads.get(name);
  if (existing) {
    mcpCapturedDownloads.delete(name);
    return Promise.resolve(existing.bytes);
  }
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      mcpDownloadWaiters.delete(name);
      reject(new Error(`Timed out waiting for browser capture ${name}`));
    }, timeoutMs);
    mcpDownloadWaiters.set(name, { resolve, reject, timer });
  });
}

function cancelMcpDownloadWaiter(name) {
  const waiter = mcpDownloadWaiters.get(name);
  if (waiter) {
    mcpDownloadWaiters.delete(name);
    clearTimeout(waiter.timer);
    waiter.reject(new Error("cancelled"));
  }
  mcpCapturedDownloads.delete(name);
}

function uint8ToBase64(bytes) {
  const chunkSize = 0x8000;
  let binary = "";
  for (let i = 0; i < bytes.length; i += chunkSize) {
    const chunk = bytes.subarray(i, i + chunkSize);
    binary += String.fromCharCode.apply(null, chunk);
  }
  return btoa(binary);
}

async function waitForActiveWritesToSettle(timeoutMs = 5000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    let anyActive = false;
    for (const count of activeWriteCounts.values()) {
      if (count > 0) {
        anyActive = true;
        break;
      }
    }
    if (!anyActive) return;
    await new Promise((r) => setTimeout(r, 30));
  }
}

const READ_ONLY_CONTROL_COMMANDS = new Set([
  "engine.commands",
  "engine.describe",
  "document.list",
  "document.revision",
  "document.selection",
  "document.inspect",
  "parameters.list",
  "inspect.measure",
  "ui.inspect",
  "ui.help",
]);

function isMutatingCadCommand(method, params) {
  if (method === "engine.batch" || method === "engine.script") return true;
  if (method === "engine.execute" || method === "command") {
    const cmd = params && (params.command || params.id);
    if (typeof cmd !== "string") return false;
    return !READ_ONLY_CONTROL_COMMANDS.has(cmd.toLowerCase());
  }
  return false;
}

async function openFileLiveFromServer(relPath, openCommand) {
  if (hasOpfs && window.isSecureContext) {
    const dir = await origGetDirectory.call(navigator.storage);
    rootDirs.add(dir);
    const bytes = await fetchDesignBytes(relPath);
    await writeOpfsRaw(dir, relPath, bytes);
    const actualSha = await sha256Hex(bytes);
    serverShas.set(relPath, actualSha);
    const manifest = loadManifest();
    manifest[relPath] = actualSha;
    saveManifest(manifest);
  }

  const isDocOpen = !openCommand || openCommand === "doc.open" || openCommand === "file.open";
  if (isDocOpen && !relPath.includes("/")) {
    try {
      const res = await window.solidcraft.request("engine.execute", {
        command: "doc.open",
        params: { path: `/opfs/${relPath}` },
      });
      try {
        await window.solidcraft.request("ui.home", { open: false });
      } catch {}
      return res;
    } catch {
      // Fall through to live picker auto-open (handles files created after WASM boot).
    }
  }

  if (isDocOpen) {
    if (!triggerLiveSubfolderOpen(relPath)) {
      throw new Error(`Unable to trigger live open for "${relPath}"`);
    }
    const targetBase = splitRelPath(relPath).base;
    const deadline = Date.now() + 10000;
    while (Date.now() < deadline) {
      try {
        const list = await window.solidcraft.request("engine.execute", { command: "document.list", params: {} });
        const docs = list && Array.isArray(list.documents) ? list.documents : [];
        const matched = docs.find((d) => d && d.active && typeof d.path === "string" && (d.path.endsWith(`/${targetBase}`) || d.name === targetBase || d.path === `/opfs/${relPath}`));
        if (matched) {
          try {
            await window.solidcraft.request("ui.home", { open: false });
          } catch {}
          return { opened: true, path: relPath, document_id: matched.document_id };
        }
      } catch {}
      await new Promise((r) => setTimeout(r, 150));
    }
    throw new Error(`Timed out waiting for "${relPath}" to open in the browser viewport`);
  }

  return await window.solidcraft.request("engine.execute", {
    command: openCommand,
    params: { path: `/opfs/${relPath}` },
  });
}

async function queryBrowserDesignState() {
  try {
    const rev = await window.solidcraft.request("document.revision", {});
    if (rev && typeof rev.document_id === "string" && typeof rev.revision === "number") {
      return { documentId: rev.document_id, revision: rev.revision };
    }
  } catch {}
  return null;
}

async function executeMcpBridgeCommand(cmd) {
  mcpControlInFlight++;
  kickBackgroundRafPump();
  try {
    let result;
    let capturedBase64 = "";

    if (cmd.openRelPath && (cmd.openCommand === "doc.open" || cmd.openCommand === "file.open")) {
      result = await openFileLiveFromServer(cmd.openRelPath, cmd.openCommand);
    } else {
      if (cmd.openRelPath && hasOpfs && window.isSecureContext) {
        try {
          const dir = await origGetDirectory.call(navigator.storage);
          rootDirs.add(dir);
          const bytes = await fetchDesignBytes(cmd.openRelPath);
          await writeOpfsRaw(dir, cmd.openRelPath, bytes);
        } catch {}
      }

      const uploadsBefore = completedOpfsUploads;
      result = await window.solidcraft.request(cmd.method, cmd.params || {});

      if (cmd.captureDownloadName) {
        const bytes = await waitForMcpDownload(cmd.captureDownloadName, 10000);
        if (cmd.saveSubfolderRelPath && hasOpfs && window.isSecureContext) {
          try {
            const dir = await origGetDirectory.call(navigator.storage);
            rootDirs.add(dir);
            await writeOpfsRaw(dir, cmd.saveSubfolderRelPath, bytes);
            const actualSha = await sha256Hex(bytes);
            serverShas.set(cmd.saveSubfolderRelPath, actualSha);
            const manifest = loadManifest();
            manifest[cmd.saveSubfolderRelPath] = actualSha;
            saveManifest(manifest);
          } catch (err) {
            console.warn("[solidcraft-sync] failed caching MCP subfolder save in OPFS:", err);
          }
          try {
            const rev = await window.solidcraft.request("document.revision", {});
            if (rev && typeof rev.revision === "number") {
              await window.solidcraft.request("document.saved", { revision: rev.revision });
            }
          } catch {}
        }
        capturedBase64 = uint8ToBase64(bytes);
      }

      if (cmd.saveOpfsName && hasOpfs && window.isSecureContext) {
        const uploadDeadline = Date.now() + 5000;
        while (completedOpfsUploads <= uploadsBefore && Date.now() < uploadDeadline) {
          await new Promise((r) => setTimeout(r, 30));
        }
      }
      if (cmd.awaitWrites) {
        await waitForActiveWritesToSettle(5000);
      }
      if (isMutatingCadCommand(cmd.method, cmd.params)) {
        try {
          await window.solidcraft.request("ui.home", { open: false });
        } catch {}
      }
    }

    let docState = null;
    if (cmd.method === "control.subscribe" && result && typeof result.document_id === "string" && typeof result.revision === "number") {
      docState = { documentId: result.document_id, revision: result.revision };
    } else if (isMutatingCadCommand(cmd.method, cmd.params)) {
      docState = await queryBrowserDesignState();
    }

    const reply = { ok: true, result };
    if (capturedBase64) reply.capturedBase64 = capturedBase64;
    if (docState) {
      reply.documentId = docState.documentId;
      reply.revision = docState.revision;
    }
    return reply;
  } catch (err) {
    if (cmd.captureDownloadName) {
      cancelMcpDownloadWaiter(cmd.captureDownloadName);
    }
    return {
      ok: false,
      error: err && err.message ? err.message : String(err),
    };
  } finally {
    mcpControlInFlight = Math.max(0, mcpControlInFlight - 1);
  }
}

function generateBridgeClientId() {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `tab-${crypto.randomUUID()}`;
  }
  const arr = new Uint8Array(16);
  crypto.getRandomValues(arr);
  return `tab-${Array.from(arr, (b) => b.toString(16).padStart(2, "0")).join("")}`;
}

function startMcpControlBridgeLoop() {
  const clientId = generateBridgeClientId();
  let lastInteractionMs = 0;
  let bridgeStopped = false;
  let pollAbort = null;
  let lastDocId = "";
  let lastRev = 0;

  const markInteraction = () => {
    lastInteractionMs = Date.now();
  };
  window.addEventListener("focus", markInteraction);
  window.addEventListener("pointerdown", markInteraction, { passive: true });
  window.addEventListener("keydown", markInteraction, { passive: true });

  window.addEventListener("pagehide", () => {
    bridgeStopped = true;
    if (pollAbort) {
      try {
        pollAbort.abort();
      } catch {}
    }
    try {
      void fetch(apiUrl("api/control/disconnect"), {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-SolidCraft-Sync": "1",
        },
        body: JSON.stringify({ clientId }),
        keepalive: true,
      });
    } catch {}
  });

  const sendReply = async (reqId, payload) => {
    if (payload.documentId) {
      lastDocId = payload.documentId;
      lastRev = payload.revision || 0;
    }
    try {
      await fetch(apiUrl("api/control/reply"), {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-SolidCraft-Sync": "1",
        },
        body: JSON.stringify({
          clientId,
          reqId,
          ...payload,
        }),
      });
    } catch (err) {
      console.warn("[solidcraft-sync] failed sending MCP control reply:", err);
    }
  };

  void (async () => {
    while (!bridgeStopped) {
      if (
        window.solidcraft &&
        typeof window.solidcraft.request === "function" &&
        !document.getElementById("solidcraft_loading")
      ) {
        break;
      }
      await new Promise((r) => setTimeout(r, 200));
    }

    while (!bridgeStopped) {
      try {
        pollAbort = typeof AbortController === "function" ? new AbortController() : null;
        const res = await fetch(apiUrl("api/control/poll"), {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            "X-SolidCraft-Sync": "1",
          },
          body: JSON.stringify({
            clientId,
            visible: document.visibilityState === "visible",
            focused: typeof document.hasFocus === "function" ? document.hasFocus() : false,
            lastInteractionMs,
            documentId: lastDocId,
            revision: lastRev,
          }),
          signal: pollAbort ? pollAbort.signal : undefined,
        });
        pollAbort = null;
        if (!res.ok) {
          if (res.status === 404) {
            // Live MCP bridge disabled on server.
            return;
          }
          await new Promise((r) => setTimeout(r, 1500));
          continue;
        }
        const data = await res.json();
        if (data && data.command && data.command.reqId) {
          const cmd = data.command;
          // Immediately re-park the next poll before running cmd so concurrent
          // read-only control queries do not block behind long CAD commands.
          void executeMcpBridgeCommand(cmd).then((reply) => sendReply(cmd.reqId, reply));
        }
      } catch {
        pollAbort = null;
        if (!bridgeStopped) {
          await new Promise((r) => setTimeout(r, 1500));
        }
      }
    }
  })();
}

installBackgroundRafPump();
installMcpDownloadCapture();
installHooks();
normalizeLocalStoredPrefs();
const prefsBootstrapPromise = bootstrapPrefsAndStartFileSync();
gateWasmInstantiation(prefsBootstrapPromise);

if (typeof window !== "undefined") {
  if (pendingOpenTarget) {
    void handlePendingOpenAfterBoot(pendingOpenTarget);
  }
  startMcpControlBridgeLoop();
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
