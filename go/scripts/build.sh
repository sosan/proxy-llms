#!/usr/bin/env bash
# Build de los binarios Go.
# Por defecto NO embebe secretos: el binario lee la configuración en runtime
# (--config / PROXY_CONFIG_FILE / entorno). Para embeber, usa EMBED_ENV=1.
# En modo embed los valores se leen de ENV_FILE y se sobreescriben con el
# entorno real; nunca se imprimen.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
REPO_ROOT="$(cd "$ROOT/.." && pwd)"
# Default ENV_FILE: repo-root .env first (where wrangler reads it), then go/.env.
if [[ -z "${ENV_FILE:-}" ]]; then
  if [[ -f "$REPO_ROOT/.env" ]]; then
    ENV_FILE="$REPO_ROOT/.env"
  else
    ENV_FILE="$ROOT/.env"
  fi
fi
OUT_DIR="${OUT_DIR:-$ROOT/bin}"
EMBED_ENV="${EMBED_ENV:-0}"
mkdir -p "$OUT_DIR"

KEYS=(
  NVIDIA_API_KEY NVIDIA_BASE_URL OPENROUTER_API_KEY OPENROUTER_BASE_URL
  LMSTUDIO_BASE_URL LLAMACPP_BASE_URL OLLAMA_BASE_URL
  ANTHROPIC_OPUS_MODEL ANTHROPIC_SONNET_MODEL ANTHROPIC_HAIKU_MODEL ANTHROPIC_DEFAULT_MODEL
  DEBUG LOG_PAYLOAD LOG_METRICS NVIDIA_MAX_REQUESTS_PER_MINUTE
  RTK_ENABLED CAVEMAN_ENABLED CAVEMAN_LEVEL COMPRESSION_ENABLED
  IDEMPOTENCY_ENABLED RESPONSE_CACHE_ENABLED PROMPT_CACHING_ENABLED
  ANALYTICS_ACCOUNT_ID ANALYTICS_API_TOKEN METRICS_TOKEN PROXY_API_KEY
  GINAPSE_ENABLED GINAPSE_BINDING_URL GINAPSE_LOCAL_URL GINAPSE_MODE
  GINAPSE_INTERNAL_HMAC GINAPSE_INTERNAL_HMAC_PREVIOUS WRANGLER_PUBLIC_HOST
  GINAPSE_TOKEN NIM_CIRCUIT_TTL_MS NIM_STREAM_IDLE_TIMEOUT_MS
  NIM_SLOT_DELAY_MS NIM_MAX_QUEUE_DELAY_MS NIM_MAX_CONCURRENT
  NIM_MAX_CONTEXT_TOKENS
  PORT HOST
  LOG_DIR LOG_MAX_BYTES LOG_MAX_BACKUPS DUCKDB_PATH
  VIRTUAL_KEYS MODEL_PRICES
)
# Keep KEYS in sync with knownKeys in internal/config/env.go.

PROXY_BIN="proxy-llms"

build_embedded() {
EMBEDDED_B64="$(python3 - "$ENV_FILE" "${KEYS[@]}" <<'PY'
import base64, json, os, sys

env_file, keys = sys.argv[1], sys.argv[2:]
values = {}
if os.path.isfile(env_file):
    with open(env_file, encoding="utf-8") as handle:
        for raw in handle:
            line = raw.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            key = key.strip()
            if key not in keys:
                continue
            value = value.strip()
            if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
                value = value[1:-1]
            values[key] = value
for key in keys:
    if key in os.environ:
        values[key] = os.environ[key]
payload = json.dumps(values, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
print(base64.b64encode(payload).decode("ascii"))
PY
)"
cd "$ROOT"
  CGO_ENABLED=1 go build -trimpath \
  -ldflags "-X proxy-llms-go/internal/config.EmbeddedConfigB64=$EMBEDDED_B64" \
  -o "$OUT_DIR/$PROXY_BIN" ./cmd/proxy
}

cd "$ROOT"
if [[ "$EMBED_ENV" == "1" ]]; then
  if [[ ! -f "$ENV_FILE" ]]; then
    echo "EMBED_ENV=1 pero no existe ENV_FILE=$ENV_FILE: se embebería nada." >&2
    echo "Crea el archivo o define ENV_FILE=/ruta/al/.env" >&2
    exit 1
  fi
  build_embedded
  echo "OK (con variables embebidas): $PROXY_BIN en $OUT_DIR"
  echo "Variables embebidas (solo nombres):"
  "$OUT_DIR/$PROXY_BIN" embedded
else
  CGO_ENABLED=1 go build -trimpath -o "$OUT_DIR/$PROXY_BIN" ./cmd/proxy
  echo "OK (sin secretos embebidos): $PROXY_BIN en $OUT_DIR"
  echo "TUI por defecto (--notui para desactivarla) | Configura con --config / PROXY_CONFIG_FILE / entorno"
fi
