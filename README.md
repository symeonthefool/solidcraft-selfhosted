# SolidCraft Self-Hosted

A self-hosted Docker container for [SolidCraft](https://github.com/tangency-labs/solidcraft) (WebAssembly CAD) that adds **persistent server-side file storage, cross-device preference sync, rolling backups, and a built-in Remote MCP server** without forking or compiling SolidCraft's Rust codebase.

Upstream SolidCraft's official `ghcr.io/tangency-labs/solidcraft-web` container serves static files only and stores designs locally inside each browser's Origin Private File System (OPFS). This project layers a Go storage + MCP reverse-proxy server, an injected browser sync shim (`web/solidcraft-sync.js`), and the matching upstream `solidcraft-cli` binary so your `.sc` files, preferences, and AI agent MCP tools all work seamlessly against the same design folder.

---

## Features

- **Full native SolidCraft Web UI:** Keeps the Start Page, 3D thumbnail previews, multiple tabs, STEP/IGES/STL/3MF/DXF/SVG import & export, and 2D drawing PDF printing completely intact.
- **Built-in Remote MCP Server (`/mcp` & `/mcp/<token>`):** Exposes SolidCraft's official `solidcraft-cli mcp` Streamable HTTP server directly on your container's HTTP(S) port, operating directly on `/data/designs/`. When an AI agent builds and saves a `.sc` file via MCP, open browser tabs automatically pull it and offer a one-click **Open** banner.
- **Client-GPU 3D UI + Optional Server GPU Acceleration for MCP:** Interactive 3D viewport rendering runs natively in your browser on your viewing device's GPU via WebGPU/WebGL2. Passing through a host NVIDIA or `/dev/dri` (Intel/AMD) GPU accelerates headless server-side MCP 3D `screenshot` renders (`--render-gpu`, auto-detected at startup with automatic CPU fallback).
- **Unified Server File Dialogs (`Save`, `Save As`, `Open`, `Rename`, Folders):** Intercepts `Save` (`Ctrl+S`), `Save As` (`Ctrl+Shift+S`), and `Open` (`Ctrl+O`) on HTTPS/localhost with an in-page Server File Dialog backed by OPFS + `/data/designs/` (prompting for a filename on the first save of `Untitled`, saving silently on subsequent `Ctrl+S`, browsing and searching nested subfolders with breadcrumbs and **`+ New Folder`** via `POST /api/mkdir`, offering one-click **Rename** / **Delete** / **Download**, and supporting **Import from Computer…** for local `.sc` / `.step` / `.stl` files).
- **Cross-device preferences sync:** Synchronizes `solidcraft.prefs` (units, navigation presets, theme, shortcuts), `solidcraft.loading-tone`, and `solidcraft.view-memory` across devices, with live `StorageEvent` updates.
- **Rolling server-side backups & conflict protection:** Every overwrite with changed bytes, rename, or deletion snapshots the previous file under `/data/backups/<relative-path>/` (default retention: `20`). Concurrent saves preserve newer server revisions as `<name> (conflict <timestamp>).sc` in the same folder.
- **Zero-compile automated updates:** GitHub Actions checks `tangency-labs/solidcraft` releases every 6 hours, validates SHA-256 checksums for both `solidcraft-web` and `solidcraft-cli`, smoke-tests the container (including live MCP modeling & screenshots), and publishes multi-arch (`linux/amd64`, `linux/arm64`) images to GHCR.

---

## Quick Start

1. Save [`compose.yaml`](compose.yaml):

   ```yaml
   name: solidcraft-selfhosted
   services:
     solidcraft:
       image: ghcr.io/symeonthefool/solidcraft-selfhosted:latest
       ports:
         - "${SOLIDCRAFT_PORT:-8080}:8080"
       environment:
         PUID: "${PUID:-1000}"
         PGID: "${PGID:-1000}"
         SOLIDCRAFT_MAX_BACKUPS: "${SOLIDCRAFT_MAX_BACKUPS:-20}"
         SOLIDCRAFT_MCP_ENABLED: "${SOLIDCRAFT_MCP_ENABLED:-true}"
         # Optional: leave blank to auto-generate ./data/mcp.token
         SOLIDCRAFT_MCP_TOKEN: "${SOLIDCRAFT_MCP_TOKEN:-}"
         SOLIDCRAFT_MCP_RENDER_GPU: "${SOLIDCRAFT_MCP_RENDER_GPU:-auto}"
       volumes:
         - ./data:/data
       restart: unless-stopped
   ```

2. Start the container:

   ```bash
   docker compose up -d
   ```

3. Open **`http://localhost:8080`** locally, or put your reverse proxy in front of port `8080` over **HTTPS** to access both the CAD UI and `/mcp` across all your devices.

---

## Remote MCP Server (`/mcp`)

SolidCraft's official `solidcraft-cli mcp --http` server runs inside the container with `--allow-path /data/designs` and is exposed through the authenticated reverse proxy on the same port as the web UI:

- **Bearer token endpoint:** `https://cad.example.com/mcp` with header `Authorization: Bearer <token>`
- **Capability-URL endpoint:** `https://cad.example.com/mcp/<token>` (convenient for MCP clients such as Antigravity whose Streamable HTTP config takes only a `url` field without custom headers)

### Finding or Setting Your Token

By default, on first startup a cryptographically random 64-character hex token is generated and saved with `0600` permissions at `./data/mcp.token`:

```bash
cat ./data/mcp.token
```

Alternatively, set `SOLIDCRAFT_MCP_TOKEN` (minimum 16 printable non-whitespace ASCII characters) in `compose.yaml` or `.env`.

> [!WARNING]
> Treat `./data/mcp.token` and `/mcp/<token>` URLs as passwords. Anyone holding the token can create, modify, and read files under `/data/designs/` via MCP.

### Connecting AI Clients

#### Antigravity (`~/.gemini/config/mcp_config.json`)

Use the capability URL so no custom headers are required:

```json
{
  "mcpServers": {
    "solidcraft": {
      "url": "https://cad.example.com/mcp/YOUR_MCP_TOKEN_HERE"
    }
  }
}
```

#### Claude Code / Streamable HTTP Clients Supporting Headers

```json
{
  "mcpServers": {
    "solidcraft": {
      "type": "http",
      "url": "https://cad.example.com/mcp",
      "headers": {
        "Authorization": "Bearer YOUR_MCP_TOKEN_HERE"
      }
    }
  }
}
```

### Live Browser Session Bridging (Real-Time Editing)

By default (`SOLIDCRAFT_MCP_LIVE_BRIDGE=true`), `/mcp` automatically bridges into your **active open SolidCraft browser tab** — just like connecting MCP to the desktop app:

- **Tab open (`mcp.mode: "live-browser"`):** MCP attaches directly to your live in-browser session (including **unsaved drawings**), applies geometry edits and camera moves right in the viewport in real time, and captures live screenshots (including from background tabs). When multiple tabs are open, requests route to the focused/visible tab most recently interacted with and fail over cleanly if that tab closes.
- **No tab open (`mcp.mode: "headless"`):** MCP transparently falls back to a warm headless `solidcraft-cli mcp --headless` session sharing `/data/designs/` using the same `Mcp-Session-Id`.
- Set `SOLIDCRAFT_MCP_LIVE_BRIDGE=false` to force headless-only mode (automatically disabled when `SOLIDCRAFT_MCP_SESSION_DESIGNS=true` or `SOLIDCRAFT_MCP_BACKEND_URL` is set).

### Saved-File Sync Between MCP and Open Browser Tabs

- When an AI agent runs `file.save_as` (e.g., `{"path": "Enclosure.sc"}` or `{"path": "Brackets/Enclosure.sc"}` inside `/data/designs`), the container writes the file to `/data/designs/` with rolling backups on overwrite.
- Any other open SolidCraft browser tab checks `/api/state` every few seconds (and immediately on window focus) and shows a compact **"Updated on server: Enclosure.sc — Open"** banner so clicking **Open** loads the updated 3D model directly in the viewport.

---

## 3D Rendering & Optional Server GPU Passthrough

Unlike streamed VNC/Selkies desktop containers (such as `linuxserver/orcaslicer`), **SolidCraft's interactive 3D viewport runs inside your browser** using **WebAssembly + WebGPU/WebGL2**. That means orbiting, sketching, and editing models already run on **your viewing laptop/tablet/desktop GPU**, never on your server's CPU.

Where a **server GPU** *does* help is **headless MCP 3D `screenshot` renders** (and `solidcraft-cli` snapshot renders) generated inside the container. When `SOLIDCRAFT_MCP_RENDER_GPU=auto` (the default), `solidcraft-server` runs `solidcraft-cli gpu --policy hardware` at boot:
- If a hardware Vulkan/EGL GPU is passed into the container, `solidcraft-cli mcp` starts with `--render-gpu`.
- If no GPU is attached, it automatically falls back to SolidCraft's built-in CPU rasterizer so headless MCP screenshots continue working reliably.

### NVIDIA Container Toolkit Example

```yaml
services:
  solidcraft:
    image: ghcr.io/symeonthefool/solidcraft-selfhosted:latest
    ports:
      - "${SOLIDCRAFT_PORT:-8080}:8080"
    environment:
      PUID: "${PUID:-1000}"
      PGID: "${PGID:-1000}"
      SOLIDCRAFT_MCP_RENDER_GPU: "auto"
      NVIDIA_VISIBLE_DEVICES: "all"
      NVIDIA_DRIVER_CAPABILITIES: "compute,graphics,utility"
    volumes:
      - ./data:/data
    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              count: 1
              capabilities: [compute, graphics, utility]
    restart: unless-stopped
```

### Intel / AMD `/dev/dri` Example (or Hybrid DRI + NVIDIA)

```yaml
    devices:
      - /dev/dri:/dev/dri
```

The container entrypoint automatically adds numeric GIDs from `/dev/dri/*` and `/dev/nvidia*` (alongside Docker `group_add`) when dropping privileges via `setpriv`, so non-root `PUID:PGID` users keep GPU device access.

### Verifying GPU & MCP Status

```bash
curl -s http://localhost:8080/api/healthz | jq .mcp
```

Example fields:
- `mcp.enabled`: whether the MCP server is enabled
- `mcp.ready`: whether `solidcraft-cli mcp` is accepting requests
- `mcp.mode`: active routing mode (`"live-browser"` when a browser tab is connected, `"headless"` otherwise)
- `mcp.liveClients`: number of connected SolidCraft browser tabs available for live bridging
- `mcp.renderGpu`: whether `--render-gpu` is active (headless mode)
- `mcp.gpu`: output from `solidcraft-cli gpu` (`landsOn`, `renderer`, `chosen` adapter)

---

## HTTPS Requirement (Reverse Proxy / Tailscale / Cloudflare Tunnel)

Browsers disable both **WebGPU** and **OPFS** on plain `http://192.168.x.x` LAN addresses because they require a [Secure Context](https://developer.mozilla.org/en-US/docs/Web/Security/Secure_Contexts). Always place this container behind HTTPS when accessing it from other devices:

> [!IMPORTANT]
> The web UI (`/`) and `/api/*` file-sync endpoints intentionally do **not** implement built-in user login. If you expose SolidCraft to the public internet rather than a private LAN/Tailnet, protect `/` and `/api/*` at your reverse proxy (for example Cloudflare Access, Authelia, Authentik, or Basic Auth). Exempt `/mcp` and `/mcp/*` from browser-redirect SSO login walls, as those routes already enforce your 256-bit `mcp.token` secret.

- **Caddy** (`Caddyfile`):
  ```caddyfile
  cad.example.com {
      reverse_proxy solidcraft:8080
  }
  ```
- **Traefik / Nginx Proxy Manager:** Forward HTTPS traffic to `http://<host>:8080`. Do not buffer or strip `Cache-Control`, `ETag`, or `Mcp-Session-Id` headers.
- **Tailscale Serve:**
  ```bash
  tailscale serve --bg 8080
  ```
- **Cloudflare Tunnel:** Point your public hostname service to `http://localhost:8080`.

---

## How Sync & Backups Work

### What is synced vs. kept device-local
- **Synced to `/data/designs/` (including nested subfolders):** Designs, STEP/mesh imports, and drawings in `/data/designs/` (including host-mounted CAD trees such as `- /srv/cad:/data/designs`) are listed via `/api/state`, browsable and globally searchable in the Server File Dialogs (`Save`, `Save As`, `Open`, `Rename`, **`+ New Folder`**), and shared directly with `/mcp`. Root-level designs pre-sync into OPFS on page load so they appear on SolidCraft's Start Page; subfolder designs are fetched on demand into matching OPFS subfolders when opened and sync saves silently back to the same subfolder. Symlinks and internal folders (`display-cache`, `__local_imports`, `channel-*`, hidden `.` entries) are excluded for safety.
- **Kept local to each browser:** `display-cache/` (512 MiB GPU mesh cache), `__local_imports/` (non-design local imports such as STEP/STL), `recovery.sc` / `recovery.json`, `keep-*` per-tab unsaved crash drafts, and `solidcraft.webgl` / `egui_memory_ron` GPU driver flags.
- **Synced to `/data/prefs.json`:** `solidcraft.prefs`, `rc:solidcraft.prefs`, `edge:solidcraft.prefs`, `solidcraft.loading-tone`, `solidcraft.view-memory`.

### Restoring backups
Every overwrite, rename, or deletion from the browser saves a timestamped snapshot inside `/data/backups/<relative-path>/`:

- From disk: copy the desired `.sc` snapshot from `./data/backups/<relative-path>/` back into `./data/designs/<relative-path>`.
- Over HTTP API:
  - List backups: `GET /api/backups` or `GET /api/backups/<relative-path>`
  - Download snapshot: `GET /api/backups/<relative-path>/<backupFile>`

---

## Automatic Updates

1. **Image updates on GitHub:** `.github/workflows/docker.yml` polls `tangency-labs/solidcraft` every 6 hours and automatically builds & publishes `:latest`, `:<version>`, and `:<major.minor>` whenever a new SolidCraft release appears on GHCR (keeping both `solidcraft-web` and `solidcraft-cli` matched to the exact same upstream version).
2. **Updating your server:**
   ```bash
   docker compose pull && docker compose up -d
   ```
   Or add [Watchtower](https://containrrr.dev/watchtower/) / [Diun](https://crazymax.dev/diun/) to automatically pull `ghcr.io/symeonthefool/solidcraft-selfhosted:latest` on a schedule.

---

## Environment Variables

| Variable | Default | Description |
|---|---|---|
| `SOLIDCRAFT_PORT` | `8080` | Host port mapped in `compose.yaml` |
| `PUID` | `1000` | UID used to run the server and own `/data` |
| `PGID` | `1000` | GID used to run the server and own `/data` |
| `SOLIDCRAFT_MAX_BACKUPS` | `20` | Rolling backup snapshots kept per design (`0` disables) |
| `SOLIDCRAFT_MAX_FILE_MB` | `256` | Maximum upload size per design file in MiB |
| `SOLIDCRAFT_LISTEN` | `:8080` | HTTP listen address inside the container |
| `SOLIDCRAFT_DATA_DIR` | `/data` | Root directory for `designs/`, `backups/`, `prefs.json`, and `mcp.token` |
| `SOLIDCRAFT_SITE_DIR` | `/srv/solidcraft` | Directory containing patched SolidCraft static assets |
| `SOLIDCRAFT_MCP_ENABLED` | `true` | Enable built-in `solidcraft-cli mcp` server and `/mcp` proxy |
| `SOLIDCRAFT_MCP_TOKEN` | *(auto)* | Bearer / URL token (`>= 16` ASCII chars); auto-generated at `/data/mcp.token` if unset |
| `SOLIDCRAFT_MCP_RENDER_GPU` | `auto` | Pass `--render-gpu` to MCP: `auto` (use if hardware GPU detected), `true`, or `false` |
| `SOLIDCRAFT_MCP_SESSION_DESIGNS` | `false` | Give each MCP HTTP client session a separate blank design (`--http-session-designs`) |
| `SOLIDCRAFT_MCP_COMPACT` | `false` | Run MCP with compact JSON output (`--compact`) |
| `SOLIDCRAFT_CLI_BIN` | `/usr/local/bin/solidcraft-cli` | Path to upstream `solidcraft-cli` binary |

---

## Building Locally

```bash
go test ./...
docker build -t solidcraft-selfhosted:test .
bash scripts/smoke-test.sh solidcraft-selfhosted:test
```

To pin a specific upstream SolidCraft version:

```bash
docker build --build-arg SOLIDCRAFT_TAG=0.67.1 -t solidcraft-selfhosted:0.67.1 .
```

---

## License & Attribution

- The server, build patcher, and sync shim in this repository are licensed under the [MIT License](LICENSE).
- SolidCraft itself is developed by [Tangency Labs](https://github.com/tangency-labs/solidcraft) (`MIT OR Apache-2.0`; brand assets under upstream `LICENSE-BRAND`, preserved in `/usr/share/doc/solidcraft/` and `/usr/share/doc/solidcraft-cli/` inside the container image). This is an independent community self-hosting project and is not affiliated with or endorsed by Tangency Labs.
