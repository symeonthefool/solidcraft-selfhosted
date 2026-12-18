# SolidCraft Self-Hosted

A self-hosted Docker container for [SolidCraft](https://github.com/tangency-labs/solidcraft) (WebAssembly CAD) that adds **persistent server-side file storage, cross-device preference sync, and rolling backups** without forking or compiling SolidCraft's Rust codebase.

Upstream SolidCraft's official `ghcr.io/tangency-labs/solidcraft-web` container serves static files only and stores designs locally inside each browser's Origin Private File System (OPFS). This project layers a lightweight Go storage backend and an injected browser sync shim (`web/solidcraft-sync.js`) onto every upstream release so your `.sc` files, units, themes, and shortcuts follow you across devices.

---

## Features

- **Full native SolidCraft Web UI:** Keeps the Start Page, 3D thumbnail previews, multiple tabs, STEP/IGES/STL/3MF/DXF/SVG import & export, and 2D drawing PDF printing completely intact.
- **Unified OPFS file manager across all browsers:** Forces Chromium browsers (`Save`, `Save As`, `Open`) to use SolidCraft's built-in `"Files in this browser"` OPFS workspace just like Firefox and Safari/iPadOS, while syncing every root design file (`.sc`, `.solidcraft`, `.scprt`, `.scasm`, `.scdwg`, `.scdwgt`, `.json`) to `/data/designs/` on your server.
- **Cross-device preferences sync:** Synchronizes `solidcraft.prefs` (units, navigation presets, theme, shortcuts), `solidcraft.loading-tone`, and `solidcraft.view-memory` across devices, with live `StorageEvent` updates.
- **Rolling server-side backups:** Every overwrite with changed bytes or deletion snapshots the previous file under `/data/backups/<filename>/` (configurable retention via `SOLIDCRAFT_MAX_BACKUPS`, default `20`).
- **Concurrent-edit conflict protection:** If an idle browser tab saves over changes made on another device, the newer server version is preserved as `<name> (conflict <timestamp>).sc` instead of being silently lost.
- **Zero-compile automated updates:** GitHub Actions checks `tangency-labs/solidcraft` releases every 6 hours, validates SHA-256 Service Worker integrity, smoke-tests the container, and publishes multi-arch (`linux/amd64`, `linux/arm64`) images to GHCR in seconds.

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
       volumes:
         - ./data:/data
       restart: unless-stopped
   ```

2. Start the container:

   ```bash
   docker compose up -d
   ```

3. Open **`http://localhost:8080`** locally, or put your reverse proxy in front of port `8080` over **HTTPS** to access it across all your devices.

---

## HTTPS Requirement (Reverse Proxy / Tailscale / Cloudflare Tunnel)

Browsers disable both **WebGPU** and **OPFS** on plain `http://192.168.x.x` LAN addresses because they require a [Secure Context](https://developer.mozilla.org/en-US/docs/Web/Security/Secure_Contexts). Always place this container behind HTTPS when accessing it from other devices:

- **Caddy** (`Caddyfile`):
  ```caddyfile
  cad.example.com {
      reverse_proxy solidcraft:8080
  }
  ```
- **Traefik / Nginx Proxy Manager:** Forward HTTPS traffic to `http://<host>:8080`. Do not buffer or strip `Cache-Control` / `ETag` headers. Works under both root (`/`) and subpaths (e.g., `/cad/`).
- **Tailscale Serve:**
  ```bash
  tailscale serve --bg 8080
  ```
- **Cloudflare Tunnel:** Point your public hostname service to `http://localhost:8080`.

---

## How Sync & Backups Work

### What is synced vs. kept device-local
- **Synced to `/data/designs/`:** User designs and drawings saved in OPFS root (`.sc`, `.solidcraft`, `.scprt`, `.scasm`, `.scdwg`, `.scdwgt`, `.json`).
- **Kept local to each browser:** `display-cache/` (512 MiB GPU mesh cache), `recovery.sc` / `recovery.json`, `keep-*` per-tab unsaved crash drafts, and `solidcraft.webgl` / `egui_memory_ron` GPU driver flags.
- **Synced to `/data/prefs.json`:** `solidcraft.prefs`, `rc:solidcraft.prefs`, `edge:solidcraft.prefs`, `solidcraft.loading-tone`, `solidcraft.view-memory`.

### Multi-device workflow
- When you open SolidCraft on a device, `solidcraft-sync.js` runs **before** WASM initializes, hydrating `localStorage` preferences and delta-syncing `/data/designs/` into OPFS so all your parts appear immediately on the Start Page.
- While a tab stays open, it periodically checks `/api/state` (and on tab focus). If designs change from another device, a non-intrusive **"Designs updated on another device — Reload"** banner appears.
- Note on multi-device saving: If you save in an older tab whose changes collide with newer changes on the server (`X-Base-SHA256` mismatch), your save succeeds and the previous server revision is preserved alongside it as `<name> (conflict YYYY-MM-DD HH-MM-SS).sc`.

### Restoring backups
Every overwrite or deletion saves a timestamped snapshot inside `/data/backups/<filename>/`:

- From disk: copy the desired `.sc` snapshot from `./data/backups/<name>/` back into `./data/designs/<name>`.
- Over HTTP API:
  - List backups: `GET /api/backups` or `GET /api/backups/<name>`
  - Download snapshot: `GET /api/backups/<name>/<backupFile>`

---

## Automatic Updates

1. **Image updates on GitHub:** `.github/workflows/docker.yml` polls `tangency-labs/solidcraft` every 6 hours and automatically builds & publishes `:latest`, `:<version>`, and `:<major.minor>` whenever a new SolidCraft release appears on GHCR.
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
| `SOLIDCRAFT_DATA_DIR` | `/data` | Root directory for `designs/`, `backups/`, and `prefs.json` |
| `SOLIDCRAFT_SITE_DIR` | `/srv/solidcraft` | Directory containing patched SolidCraft static assets |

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
- SolidCraft itself is developed by [Tangency Labs](https://github.com/tangency-labs/solidcraft) (`MIT OR Apache-2.0`; brand assets under upstream `LICENSE-BRAND`, preserved in `/usr/share/doc/solidcraft/` inside the container image). This is an independent community self-hosting project and is not affiliated with or endorsed by Tangency Labs.
