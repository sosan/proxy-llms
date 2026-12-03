#!/usr/bin/env bash
# Lanza el binario construido con scripts/build.sh. La configuración embebida
# ya está dentro del ejecutable; las variables del entorno en tiempo de
# ejecución tienen prioridad y permiten sobreescribir cualquier valor.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
BIN="${BIN:-$ROOT/bin/proxy-llms}"

if [[ ! -x "$BIN" ]]; then
  echo "No existe $BIN. Ejecuta primero: $SCRIPT_DIR/build.sh" >&2
  exit 1
fi

if [[ -n "${CONFIG_FILE:-}" ]] && [[ "$*" != *"--config"* ]]; then
  set -- --config "$CONFIG_FILE" "$@"
fi

echo "Lanzando $BIN (PORT=${PORT:-${PROXY_PORT:-8787}})" >&2
exec "$BIN" "$@"
