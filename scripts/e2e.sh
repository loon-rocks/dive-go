#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
free_port() {
  python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'
}
port="$(free_port)"
pid=""
llm_pid=""

cleanup() {
  if [ -n "$llm_pid" ]; then
    kill "$llm_pid" 2>/dev/null || true
    wait "$llm_pid" 2>/dev/null || true
  fi
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

dive_bin="${DIVE_BIN:-dive}"
cp -R "$root/testdata/e2e/." "$work/project"
chat=""
if [ -n "${DIVE_BIN:-}" ]; then
  cp -R "$root/testdata/e2e-ask/." "$work/project"
  cp -R "$root/testdata/e2e-chat/." "$work/project"
  llm_port="$(free_port)"
  cat >>"$work/project/.dive/config.toml" <<EOF

[providers.fake]
type = "openai_compat"
base_url = "http://127.0.0.1:$llm_port/v1"

[models.chat]
provider = "fake"
model = "fake"
EOF
  (cd "$root" && go build -o "$work/fakellm" ./internal/e2e/fakellm)
  "$work/fakellm" -addr "127.0.0.1:$llm_port" >"$work/fakellm.log" 2>&1 &
  llm_pid=$!
  chat=1
fi
mkdir -p "$work/home"
(
  cd "$work/project"
  HOME="$work/home" DIVE_STORAGE=memory exec "$dive_bin" serve --dev-key --listen "127.0.0.1:$port"
) >"$work/serve.log" 2>&1 &
pid=$!

for _ in $(seq 1 50); do
  if curl -sf "http://127.0.0.1:$port/healthz" >/dev/null; then
    break
  fi
  sleep 0.2
done
curl -sf "http://127.0.0.1:$port/healthz" >/dev/null || { cat "$work/serve.log"; exit 1; }

export DIVE_E2E_URL="http://127.0.0.1:$port"
export DIVE_DEV_KEY="$work/home/.local/share/dive/serve/dev-key.pem"
export DIVE_E2E_CHAT="$chat"
status=0
(cd "$root" && go test -race -count=1 -run 'AgainstDiveServe' -v .) || status=$?
if [ -n "$chat" ]; then
  (cd "$root/examples/chat" && go test -race -count=1 -run 'AgainstDiveServe' -v .) || status=$?
fi
if [ "$status" -ne 0 ]; then
  cat "$work/serve.log"
fi
exit "$status"
