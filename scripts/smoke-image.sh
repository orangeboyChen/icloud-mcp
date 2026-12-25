#!/usr/bin/env bash
set -euo pipefail

image=${1:?use smoke-image.sh IMAGE}
name=messages-smoke-$$
network=$name-net
cleanup() {
  docker rm -f "$name" "$name-db" >/dev/null 2>&1 || true
  docker network rm "$network" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker network create "$network" >/dev/null
export POSTGRES_PASSWORD=$(openssl rand -hex 20)
export INGEST_API_KEY=$(openssl rand -hex 20)
export MCP_API_KEY=$(openssl rand -hex 20)
docker run -d --rm --name "$name-db" --network "$network" -e POSTGRES_PASSWORD postgres:17-alpine >/dev/null
for i in {1..40}; do
  if docker exec "$name-db" pg_isready -h 127.0.0.1 -U postgres >/dev/null; then break; fi
  sleep 1
done
export DATABASE_URL="postgres://postgres:$POSTGRES_PASSWORD@$name-db:5432/postgres?sslmode=disable"
docker run -d --rm --name "$name" --network "$network" -p 127.0.0.1::8080 \
  --read-only --cap-drop ALL -e DATABASE_URL -e INGEST_API_KEY -e MCP_API_KEY "$image" >/dev/null
addr=$(docker port "$name" 8080/tcp)
# Docker can publish the port before the service has finished its migrations.
for attempt in {1..45}; do
  if curl -fs --connect-timeout 2 --max-time 3 "http://$addr/healthz"; then break; fi
  if [[ "$attempt" == 45 ]] || [[ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" != true ]]; then
    echo 'Service failed to become healthy.' >&2
    exit 1
  fi
  sleep 1
done
python3 - "$addr" <<'PY'
import json, os, sys, urllib.request, urllib.error

def call(path, key, payload=None):
    headers = {"Authorization": "Bearer " + os.environ[key], "Accept": "application/json, text/event-stream", "Content-Type":"application/json"}
    request = urllib.request.Request("http://" + sys.argv[1] + path, None if payload is None else json.dumps(payload).encode(), headers)
    with urllib.request.urlopen(request, timeout=10) as res:
        return json.load(res)

write = "INGEST_API_KEY"
read = "MCP_API_KEY"
window = call("/v1/messages/window", write)
sample = {"body": 'synthetic "multi-line"\n🍊', "date": window["until"]}
payload = {"records": json.dumps(sample,ensure_ascii=False), "count": "1", "window":window["window"]}
# Simulate an older phone that serialized an attachment as an empty body.
attachment = {"date":window["until"], "body":""}
legacy = {"records":json.dumps(attachment), "count":"1", "window":window["window"]}
assert call("/v1/messages/ingest",write,legacy)["inserted"] == 0
for attempt in range(2):
    result = call("/v1/messages/ingest", write, payload)
    assert result["received"] == result["inserted"] == 1
result = call("/mcp", read, {"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_messages","arguments":{}}})
rows = result["result"]["structuredContent"]["messages"]
assert len(rows) == 1 and rows[0]["body"] == sample["body"] and rows[0]["service"] == "unknown"
try:
    call("/v1/messages/window", read)
except urllib.error.HTTPError as exc:
    assert exc.code == 401
else:
    raise AssertionError("read key accepted on ingest")
print("Image smoke passed: authenticated window, JSON text, replay, MCP and key isolation.")
PY
