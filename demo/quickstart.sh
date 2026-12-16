#!/usr/bin/env bash
# End-to-end AIGate demo against a local mock OpenAI-compatible upstream.
#
# Requirements: Docker, curl, python3.
# Usage:
#   ./demo/quickstart.sh
#   AIGATE_IMAGE=aigate:0.1.0 ./demo/quickstart.sh   # use a locally built image
set -euo pipefail

IMAGE="${AIGATE_IMAGE:-ghcr.io/tencentcloud/aigate:0.1.0}"
CONTAINER="aigate-demo"
ADMIN_TOKEN="demo-admin-token"
BASE="http://127.0.0.1:18080"
UPSTREAM_PORT="18081"
TMP_DIR="$(mktemp -d)"

cleanup() {
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  if [[ -n "${MOCK_PID:-}" ]]; then
    kill "$MOCK_PID" >/dev/null 2>&1 || true
    wait "$MOCK_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

json_field() {
  python3 - "$1" "$2" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    print(json.load(f)[sys.argv[2]])
PY
}

echo "==> starting mock upstream on :$UPSTREAM_PORT"
python3 "$(dirname "$0")/mock_upstream.py" >"$TMP_DIR/mock.log" 2>&1 &
MOCK_PID=$!
sleep 1

echo "==> starting AIGate ($IMAGE) on :18080"
docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
docker run -d --name "$CONTAINER" \
  -p "18080:8080" \
  -v aigate-demo-data:/data \
  --add-host=host.docker.internal:host-gateway \
  "$IMAGE" \
  -db-type sqlite -db-dsn /data/aigate.db \
  -init-admin-token "$ADMIN_TOKEN" \
  -allow-private-upstreams >/dev/null

for _ in $(seq 1 30); do
  if curl -fsS "$BASE/healthz" >/dev/null 2>&1; then break; fi
  sleep 1
done
curl -fsS "$BASE/healthz" >/dev/null

echo "==> creating credential, provider model, service model, target, user and key"
# 上游密钥只存在凭据里；上游模型行经 credential_id 引用它。
curl -fsS -X POST "$BASE/admin/credentials" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "demo-credential",
    "secrets": [{"key": "Authorization", "value": "Bearer demo-upstream-key"}]
  }' >"$TMP_DIR/credential.json"
CREDENTIAL_ID="$(json_field "$TMP_DIR/credential.json" id)"

curl -fsS -X POST "$BASE/admin/provider-models" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{
    \"provider\": \"demo\",
    \"model_id\": \"demo-model\",
    \"model_name\": \"Demo Model\",
    \"url\": \"http://host.docker.internal:$UPSTREAM_PORT/v1\",
    \"credential_id\": $CREDENTIAL_ID,
    \"model_type\": \"openai-completions\",
    \"enabled\": true
  }" >"$TMP_DIR/provider-model.json"
PROVIDER_MODEL_ID="$(json_field "$TMP_DIR/provider-model.json" id)"

# 下游服务模型是客户端请求的公开名；它经关联边指向候选上游。
# 只有一条候选边时 decision 策略直接短路选它，不会调用决策模型；
# decision_model_id 仍须是合法配置（指向一个 provider_models 行）。
curl -fsS -X POST "$BASE/admin/service-models" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{
    \"name\": \"demo-model\",
    \"routing_strategy\": \"decision\",
    \"routing_strategy_args\": \"{\\\"decision_model_id\\\": $PROVIDER_MODEL_ID}\"
  }" >"$TMP_DIR/service-model.json"
SERVICE_MODEL_ID="$(json_field "$TMP_DIR/service-model.json" id)"

curl -fsS -X POST "$BASE/admin/service-models/$SERVICE_MODEL_ID/targets" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{\"provider_model_id\": $PROVIDER_MODEL_ID}" >"$TMP_DIR/target.json"

curl -fsS -X POST "$BASE/admin/users" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"username":"demo"}' >"$TMP_DIR/user.json"
USER_ID="$(json_field "$TMP_DIR/user.json" id)"

curl -fsS -X POST "$BASE/admin/keys" \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{
    \"name\": \"demo key\",
    \"user_id\": $USER_ID,
    \"bindings\": [{\"service_model_id\": $SERVICE_MODEL_ID}]
  }" >"$TMP_DIR/key.json"
API_KEY="$(json_field "$TMP_DIR/key.json" token)"

echo "==> calling /v1/chat/completions with model=demo-model"
curl -fsS -X POST "$BASE/v1/chat/completions" \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "demo-model",
    "messages": [{"role": "user", "content": "Say hello"}],
    "max_tokens": 64
  }' | python3 -m json.tool

echo
echo "==> demo complete. Admin API: $BASE/admin (Bearer $ADMIN_TOKEN)"
