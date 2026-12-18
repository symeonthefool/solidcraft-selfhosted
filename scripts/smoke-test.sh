#!/usr/bin/env bash
set -euo pipefail

IMAGE="${1:-solidcraft-selfhosted:test}"
CONTAINER_NAME="solidcraft-smoke-$$-$RANDOM"
TMP_DATA="$(mktemp -d)"

cleanup() {
  docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  rm -rf "$TMP_DATA" >/dev/null 2>&1 || true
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

echo "[smoke] Waiting for /api/healthz..."
healthy=0
for _ in $(seq 1 40); do
  if curl -fsS "${BASE_URL}/api/healthz" >/tmp/smoke-healthz-$$.json 2>/dev/null; then
    healthy=1
    break
  fi
  sleep 0.5
done
if [ "$healthy" -ne 1 ]; then
  echo "ERROR: Container failed health check; logs:"
  docker logs "$CONTAINER_NAME" || true
  exit 1
fi

python3 - <<'PY' /tmp/smoke-healthz-$$.json
import json, sys
with open(sys.argv[1]) as f:
    data = json.load(f)
assert data.get("ok") is True, data
assert data.get("solidcraftVersion"), f"missing solidcraftVersion: {data}"
print(f"[smoke] Healthy! Upstream SolidCraft version: {data['solidcraftVersion']}")
PY
rm -f /tmp/smoke-healthz-$$.json

echo "[smoke] Verifying index.html and sw.js patches..."
INDEX_HTML="$(curl -fsS "${BASE_URL}/")"
echo "$INDEX_HTML" | grep -q "import './solidcraft-sync.js';"

SW_JS="$(curl -fsS "${BASE_URL}/sw.js")"
echo "$SW_JS" | grep -q 'startsWith(url("api/"))'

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

echo "[smoke] Verifying design CRUD, rolling backups, conflict copy, prefs, and traversal rejection..."
python3 - <<'PY' "$BASE_URL"
import json, sys, urllib.error, urllib.request

base = sys.argv[1]

def req(method, path, body=None, headers=None):
    r = urllib.request.Request(base + path, data=body, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(r) as resp:
            return resp.status, dict(resp.headers), resp.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()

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
import http.client
from urllib.parse import urlparse
parsed = urlparse(base)
for bad in ["/api/files/../secret.sc", "/api/files/..%2Fsecret.sc", "/api/files/recovery.sc", "/api/files/keep-12-0.sc"]:
    conn = http.client.HTTPConnection(parsed.hostname, parsed.port)
    conn.request("PUT", bad, b"x")
    resp = conn.getresponse()
    resp.read()
    conn.close()
    assert resp.status == 400, f"expected 400 for {bad}, got {resp.status}"

print("[smoke] All API checks passed!")
PY
