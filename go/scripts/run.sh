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

# DuckDB solo permite un proceso por archivo. Si el binario anterior sigue
# vivo (típico tras recompilar: aparece como "(deleted)"), el arranque muere
# con un error de lock que antes solo acababa en el log. Avisamos aquí.
if [[ "${SKIP_RUNNING_CHECK:-0}" != "1" ]] && command -v pgrep >/dev/null 2>&1; then
  running=""
  for pid in $(pgrep -f '(^|/)proxy-llms([[:space:]]|$)' || true); do
    [[ "$pid" == "$$" || "$pid" == "$PPID" ]] && continue
    cmd="$(ps -p "$pid" -o cmd= 2>/dev/null || true)"
    [[ -n "$cmd" ]] && running+="  PID $pid: $cmd"$'\n'
  done
  if [[ -n "$running" ]]; then
    echo "Ya hay una instancia de proxy-llms en marcha:" >&2
    printf '%s' "$running" >&2
    echo "DuckDB permite un solo proceso por archivo: para el anterior antes de relanzar." >&2
    echo "  kill -TERM <PID>" >&2
    echo "(define SKIP_RUNNING_CHECK=1 para omitir esta comprobación)" >&2
    exit 1
  fi
fi

if [[ -n "${CONFIG_FILE:-}" ]] && [[ "$*" != *"--config"* ]]; then
  set -- --config "$CONFIG_FILE" "$@"
fi

echo "Lanzando $BIN (HOST=${HOST:-127.0.0.1} PORT=${PORT:-${PROXY_PORT:-8787}})" >&2
exec "$BIN" "$@"
