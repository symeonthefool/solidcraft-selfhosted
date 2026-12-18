#!/usr/bin/env bash
set -euo pipefail

IMAGE="${1:-solidcraft-selfhosted:test}"
CONTAINER_NAME="solidcraft-smoke-$$-$RANDOM"
TMP_DATA="$(mktemp -d)"

cleanup() {
  docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  rm -rf "$TMP_DATA" "/tmp/smoke-healthz-$$.json" >/dev/null 2>&1 || true
}
trap cleanup EXIT

PORT="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')"
BASE_URL="http://127.0.0.1:${PORT}"

echo "[smoke] Starting $IMAGE on $BASE_URL (data=$TMP_DATA)"
docker run -d --name "$CONTAINER_NAME" \
  -p "127.0.0.1:${PORT}:8080" \
  -e PUID="$(id -u)" \
  -e PGID="$(id -g)" \
  -e SOLIDCRAFT_MAX_BACKUPS=3 \
  -v "${TMP_DATA}:/data" \
  "$IMAGE" >/dev/null

echo "[smoke] Waiting for /api/healthz and MCP readiness..."
healthy=0
for _ in $(seq 1 60); do
  if curl -fsS "${BASE_URL}/api/healthz" >/tmp/smoke-healthz-$$.json 2>/dev/null; then
    if python3 - <<'PY' /tmp/smoke-healthz-$$.json >/dev/null 2>&1
import json, sys
with open(sys.argv[1]) as f:
    data = json.load(f)
assert data.get("ok") is True
mcp = data.get("mcp", {})
assert mcp.get("enabled") is True
assert mcp.get("ready") is True
PY
    then
      healthy=1
      break
    fi
  fi
  sleep 0.5
done
if [ "$healthy" -ne 1 ]; then
  echo "ERROR: Container or MCP backend failed health check; last healthz & logs:"
  cat /tmp/smoke-healthz-$$.json 2>/dev/null || true
  docker logs "$CONTAINER_NAME" || true
  rm -f /tmp/smoke-healthz-$$.json
  exit 1
fi

python3 - <<'PY' /tmp/smoke-healthz-$$.json
import json, sys
with open(sys.argv[1]) as f:
    data = json.load(f)
print(f"[smoke] Healthy! Upstream SolidCraft={data['solidcraftVersion']} MCP={data['mcp']}")
PY
rm -f /tmp/smoke-healthz-$$.json

echo "[smoke] Verifying index.html and sw.js patches..."
INDEX_HTML="$(curl -fsS "${BASE_URL}/")"
if [[ "$INDEX_HTML" != *"import './solidcraft-sync.js';"* ]]; then
  echo "ERROR: patched index.html missing solidcraft-sync.js import" >&2
  exit 1
fi

SW_JS="$(curl -fsS "${BASE_URL}/sw.js")"
if [[ "$SW_JS" != *'reqPath.startsWith(url("api/"))'* ]] || [[ "$SW_JS" != *'reqPath.startsWith(url("mcp/"))'* ]] || [[ "$SW_JS" != *'/* @cross-cache-reuse */'* ]]; then
  echo "ERROR: patched sw.js missing api/, mcp/ bypass, or cross-cache reuse marker" >&2
  exit 1
fi

STATE_VERSIONS="$(curl -fsS "${BASE_URL}/api/state")"
python3 - <<'PY' "$STATE_VERSIONS"
import json, sys
st = json.loads(sys.argv[1])
assert st.get("appVersion"), f"missing appVersion in /api/state: {st}"
assert st.get("syncVersion"), f"missing syncVersion in /api/state: {st}"
print(f"[smoke] Version check OK: appVersion={st['appVersion']} syncVersion={st['syncVersion']}")
PY

echo "[smoke] Verifying every file in build.json matches SHA-256 over HTTP..."
BUILD_JSON="$(curl -fsS "${BASE_URL}/build.json")"
python3 - <<'PY' "$BASE_URL" "$BUILD_JSON"
import hashlib, json, sys, urllib.request

base_url = sys.argv[1]
manifest = json.loads(sys.argv[2])
files = manifest.get("files", [])
assert len(files) >= 3, f"expected >= 3 manifest entries, got {len(files)}"
names = {e["file"] for e in files}
assert "index.html" in names and "solidcraft-sync.js" in names, names

for entry in files:
    url = f"{base_url}/{entry['file']}"
    with urllib.request.urlopen(url) as resp:
        assert resp.status == 200, (url, resp.status)
        body = resp.read()
    got_sha = hashlib.sha256(body).hexdigest()
    assert got_sha == entry["sha256"], f"SHA mismatch for {entry['file']}: {got_sha} != {entry['sha256']}"
    assert len(body) == entry["size"], f"size mismatch for {entry['file']}: {len(body)} != {entry['size']}"
print(f"[smoke] Verified {len(files)} manifest files (SHA-256 & byte lengths match)")
PY

echo "[smoke] Verifying design CRUD, rolling backups, conflict copy, prefs, traversal rejection, and Remote MCP..."
MCP_TOKEN="$(tr -d '[:space:]' < "${TMP_DATA}/mcp.token")"
if [ "${#MCP_TOKEN}" -lt 16 ]; then
  echo "ERROR: generated mcp.token missing or too short"
  exit 1
fi

python3 - <<'PY' "$BASE_URL" "$MCP_TOKEN" "$TMP_DATA"
import base64, http.client, json, os, sys, urllib.error, urllib.request
from pathlib import Path
from urllib.parse import urlparse

base = sys.argv[1]
mcp_token = sys.argv[2]
tmp_data = Path(sys.argv[3])

def req(method, path, body=None, headers=None):
    r = urllib.request.Request(base + path, data=body, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(r, timeout=30) as resp:
            return resp.status, {k.lower(): v for k, v in resp.headers.items()}, resp.read()
    except urllib.error.HTTPError as e:
        return e.code, {k.lower(): v for k, v in e.headers.items()}, e.read()

# PUT /api/files/Bracket%20(1).sc
st, _, b1 = req("PUT", "/api/files/Bracket%20(1).sc", b"v1-bytes", {"Content-Type": "application/octet-stream"})
assert st == 200, st
j1 = json.loads(b1)
sha1 = j1["sha256"]

# GET back
st, _, got = req("GET", "/api/files/Bracket%20(1).sc")
assert st == 200 and got == b"v1-bytes", (st, got)

# Overwrite with matching X-Base-SHA256 -> creates rolling backup, no conflict
st, _, b2 = req("PUT", "/api/files/Bracket%20(1).sc", b"v2-bytes", {"X-Base-SHA256": sha1})
assert st == 200, st
j2 = json.loads(b2)
assert not j2.get("conflictCopy"), j2

st, _, blist = req("GET", "/api/backups/Bracket%20(1).sc")
assert st == 200, st
backups = json.loads(blist)["backups"]
assert len(backups) == 1, backups

# Overwrite with stale X-Base-SHA256 -> creates conflictCopy
st, _, b3 = req("PUT", "/api/files/Bracket%20(1).sc", b"v3-stale", {"X-Base-SHA256": sha1})
assert st == 200, st
j3 = json.loads(b3)
conflict_name = j3.get("conflictCopy")
assert conflict_name, f"expected conflictCopy in {j3}"
st, _, cbytes = req("GET", "/api/files/" + urllib.request.quote(conflict_name))
assert st == 200 and cbytes == b"v2-bytes", (st, cbytes)

# DELETE design -> creates _deleted_ backup
st, _, _ = req("DELETE", "/api/files/Bracket%20(1).sc")
assert st == 200, st
st, _, blist2 = req("GET", "/api/backups/Bracket%20(1).sc")
assert any("_deleted_" in x["backupFile"] for x in json.loads(blist2)["backups"])

# Prefs sync
st, _, p1 = req("PUT", "/api/prefs", json.dumps({"items": {"solidcraft.loading-tone": "light"}}).encode())
assert st == 200 and json.loads(p1)["revision"] == 1, (st, p1)

# Traversal and reserved name rejections (HTTP 400)
parsed = urlparse(base)
for bad in ["/api/files/../secret.sc", "/api/files/..%2Fsecret.sc", "/api/files/recovery.sc", "/api/files/keep-123-0.sc", "/api/files/foo.sc.bak"]:
    conn = http.client.HTTPConnection(parsed.hostname, parsed.port)
    conn.request("PUT", bad, b"x")
    resp = conn.getresponse()
    resp.read()
    conn.close()
    assert resp.status == 400, f"expected 400 for {bad}, got {resp.status}"

# --- Remote MCP checks ---
# 1. Unauthenticated / invalid-token requests must return 401
init_payload = json.dumps({
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "smoke", "version": "1"}},
}).encode()

st, _, _ = req("POST", "/mcp", init_payload, {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
assert st == 401, f"expected 401 for unauthenticated /mcp, got {st}"

st, _, _ = req("POST", "/mcp/invalid-token-value", init_payload, {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
assert st == 401, f"expected 401 for invalid /mcp/<token>, got {st}"

# 2. Initialize via Bearer header on /mcp (simulating remote HTTPS origin too)
st, hdrs, init_body = req("POST", "/mcp", init_payload, {
    "Authorization": f"Bearer {mcp_token}",
    "Origin": "https://cad.example.com",
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
})
assert st == 200, (st, init_body)
sid = hdrs.get("mcp-session-id")
assert sid, f"missing Mcp-Session-Id header: {hdrs}"

# Send notifications/initialized
st, _, notif_body = req("POST", "/mcp", json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized"}).encode(), {
    "Authorization": f"Bearer {mcp_token}",
    "Mcp-Session-Id": sid,
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
})
assert st in (200, 202, 204), (st, notif_body)

def mcp_call(rpc_id, name, arguments, path=f"/mcp/{mcp_token}"):
    payload = json.dumps({
        "jsonrpc": "2.0",
        "id": rpc_id,
        "method": "tools/call",
        "params": {"name": name, "arguments": arguments},
    }).encode()
    st, _, raw = req("POST", path, payload, {
        "Mcp-Session-Id": sid,
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
    })
    assert st == 200, (name, st, raw)
    data = json.loads(raw)
    assert "error" not in data, (name, data)
    res = data["result"]
    assert res.get("isError") is not True, (name, res)
    return res

# 3. Model a 30x20x10 box via /mcp/<token> (secret URL auth)
mcp_call(2, "batch", {
    "commands": [{"command": "solid.box", "params": {"length": 30, "width": 20, "height": 10, "body_name": "SmokeBox"}}]
})

# 4. Measure volume == 6000 mm3
m_res = mcp_call(3, "measure", {})
m_json = json.loads(m_res["content"][0]["text"])
assert abs(m_json["total"]["volume_mm3"] - 6000.0) < 1e-4, m_json

# 5. Screenshot -> valid PNG
s_res = mcp_call(4, "screenshot", {"view": "iso"})
images = [c for c in s_res["content"] if c.get("type") == "image" and c.get("mimeType") == "image/png"]
assert images, f"missing image/png in screenshot result: {s_res}"
png_bytes = base64.b64decode(images[0]["data"])
assert png_bytes.startswith(b"\x89PNG\r\n\x1a\n"), "decoded screenshot is not valid PNG"
print(f"[smoke] MCP screenshot verified ({len(png_bytes)} bytes PNG)")

# 6. Save McpSmokeBox.sc -> verify visible in /api/state & downloadable via /api/files/McpSmokeBox.sc
mcp_call(5, "execute", {"command": "file.save_as", "params": {"path": "McpSmokeBox.sc"}})
st, _, state_raw = req("GET", "/api/state")
assert st == 200
state = json.loads(state_raw)
first_entry = next((f for f in state["files"] if f["name"] == "McpSmokeBox.sc"), None)
assert first_entry and first_entry["size"] > 0, state["files"]
st, _, sc_bytes = req("GET", "/api/files/McpSmokeBox.sc")
assert st == 200 and len(sc_bytes) > 0, (st, len(sc_bytes))

# 7. Overwrite existing McpSmokeBox.sc via MCP + write stray.sc.bak -> verify *.bak files never appear in /api/state
mcp_call(6, "batch", {
    "commands": [{"command": "solid.box", "params": {"length": 10, "width": 10, "height": 10, "body_name": "SmokeBox2"}}]
})
mcp_call(7, "execute", {"command": "file.save_as", "params": {"path": "McpSmokeBox.sc"}})
(tmp_data / "designs" / "stray.sc.bak").write_bytes(b"backup")
st, _, state2_raw = req("GET", "/api/state")
assert st == 200
state2 = json.loads(state2_raw)
names2 = [f["name"] for f in state2["files"]]
assert not any(n.lower().endswith(".bak") for n in names2), f".bak file leaked into /api/state: {names2}"
second_entry = next((f for f in state2["files"] if f["name"] == "McpSmokeBox.sc"), None)
assert second_entry and second_entry["sha256"] != first_entry["sha256"], (first_entry, second_entry)

# 8. POST /api/rename checks: atomic rename + 409 collision protection
req("PUT", "/api/files/CollisionTarget.sc", b"existing-data")
st, _, _ = req("POST", "/api/rename", json.dumps({"from": "McpSmokeBox.sc", "to": "CollisionTarget.sc", "overwrite": False}).encode(), {"Content-Type": "application/json"})
assert st == 409, f"expected 409 conflict on /api/rename, got {st}"
st, _, rn1 = req("POST", "/api/rename", json.dumps({"from": "McpSmokeBox.sc", "to": "McpSmokeRenamed.sc", "overwrite": False}).encode(), {"Content-Type": "application/json"})
assert st == 200 and json.loads(rn1)["to"] == "McpSmokeRenamed.sc", (st, rn1)
st, _, rn2 = req("POST", "/api/rename", json.dumps({"from": "McpSmokeRenamed.sc", "to": "McpSmokeBox.sc", "overwrite": False}).encode(), {"Content-Type": "application/json"})
assert st == 200 and json.loads(rn2)["to"] == "McpSmokeBox.sc", (st, rn2)

# 9. Subfolder API checks: POST /api/mkdir, PUT/GET/rename/delete in nested folders, and MCP subfolder save
st, _, mk_raw = req("POST", "/api/mkdir", json.dumps({"path": "SubProject/RevA"}).encode(), {"Content-Type": "application/json"})
assert st == 200 and json.loads(mk_raw)["path"] == "SubProject/RevA", (st, mk_raw)
st, _, _ = req("PUT", "/api/files/SubProject/RevA/SubBracket.sc", b"sub-v1", {"Content-Type": "application/octet-stream"})
assert st == 200, st
st, _, sub_bytes = req("GET", "/api/files/SubProject/RevA/SubBracket.sc")
assert st == 200 and sub_bytes == b"sub-v1", (st, sub_bytes)
st, _, rn_sub = req("POST", "/api/rename", json.dumps({"from": "SubProject/RevA/SubBracket.sc", "to": "SubProject/RevB/SubBracket.sc", "overwrite": False}).encode(), {"Content-Type": "application/json"})
assert st == 200 and json.loads(rn_sub)["to"] == "SubProject/RevB/SubBracket.sc", (st, rn_sub)
st, _, state_sub_raw = req("GET", "/api/state")
assert st == 200
state_sub = json.loads(state_sub_raw)
assert "SubProject/RevA" in state_sub.get("dirs", []) and "SubProject/RevB" in state_sub.get("dirs", []), state_sub.get("dirs")
assert any(f["name"] == "SubProject/RevB/SubBracket.sc" for f in state_sub["files"]), state_sub["files"]

# Verify MCP can save directly into a subfolder under /data/designs
mcp_call(8, "execute", {"command": "file.save_as", "params": {"path": "SubProject/McpSubBox.sc"}})
st, _, state_mcp_sub = req("GET", "/api/state")
assert st == 200
assert any(f["name"] == "SubProject/McpSubBox.sc" for f in json.loads(state_mcp_sub)["files"]), state_mcp_sub
st, _, _ = req("DELETE", "/api/files/SubProject/RevB/SubBracket.sc")
assert st == 200

print("[smoke] All API, subfolder, and Remote MCP checks passed!")
PY
