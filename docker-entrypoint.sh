#!/bin/sh
set -eu

DATA_DIR="${SOLIDCRAFT_DATA_DIR:-/data}"
PUID="${PUID:-1000}"
PGID="${PGID:-1000}"
MCP_HOME_DIR="/tmp/solidcraft-home"
MCP_CACHE_DIR="/tmp/solidcraft-cache"
MCP_RUNTIME_DIR="/tmp/solidcraft-runtime"

mkdir -p "$DATA_DIR/designs" "$DATA_DIR/backups" "$MCP_HOME_DIR" "$MCP_CACHE_DIR" "$MCP_RUNTIME_DIR"
chmod 700 "$MCP_RUNTIME_DIR"

if [ "$(id -u)" = "0" ]; then
    chown "$PUID:$PGID" "$DATA_DIR" "$DATA_DIR/designs" "$DATA_DIR/backups" "$MCP_HOME_DIR" "$MCP_CACHE_DIR" "$MCP_RUNTIME_DIR"
    for f in "$DATA_DIR/prefs.json" "$DATA_DIR/mcp.token"; do
        if [ -f "$f" ]; then
            chown "$PUID:$PGID" "$f"
        fi
    done

    GIDS="$PGID"
    add_gid() {
        gid="$1"
        case "$gid" in
            ""|*[!0-9]*) return 0 ;;
            0) return 0 ;;
        esac
        case ",$GIDS," in
            *,"$gid",*) ;;
            *) GIDS="$GIDS,$gid" ;;
        esac
    }

    for gid in $(id -G 2>/dev/null || true); do
        add_gid "$gid"
    done

    for dev in /dev/dri/render* /dev/dri/card* /dev/nvidia*; do
        if [ -e "$dev" ]; then
            dev_gid="$(stat -c '%g' "$dev" 2>/dev/null || true)"
            add_gid "$dev_gid"
        fi
    done

    exec setpriv --reuid="$PUID" --regid="$PGID" --groups="$GIDS" /usr/local/bin/solidcraft-server "$@"
fi

exec /usr/local/bin/solidcraft-server "$@"
