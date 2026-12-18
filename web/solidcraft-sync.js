// SolidCraft Self-Hosted Browser Sync Shim
//
// Loaded via `import './solidcraft-sync.js';` inside Trunk's `<script type="module">` before
// WASM initialization so that:
//   1. Desktop Chromium browsers use SolidCraft's built-in OPFS "Files in this browser" manager
//      just like Firefox and Safari/iPadOS (by hiding showOpenFilePicker/showSaveFilePicker).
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

// Step 1: Unify Chromium with Firefox/Safari so Save/Open use OPFS instead of OS-local disk handles.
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

const rootDirs = new WeakSet();
const rootFileHandles = new WeakMap();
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

function collectLocalSyncedPrefs() {
  const items = {};
  for (const key of SYNCED_PREF_KEYS) {
    const val = safeGetItem(key);
    if (val !== null) {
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
    const newVal = hasNew ? items[key] : null;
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
      const stream = await origCreateWritable.call(this, options);
      const name = rootFileHandles.get(this);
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

const pendingOpenTarget = typeof window !== "undefined" ? consumePendingOpenTarget() : null;

installHooks();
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
