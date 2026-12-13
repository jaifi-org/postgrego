#!/usr/bin/env bash
# Runner de migrations (goose) em container one-shot na rede interna.
# A senha é lida do arquivo de segredo dentro do container, nunca da linha de
# comando.
#
# Uso: ./scripts/migrate.sh [up|down|status|redo|reset|version]
#
# Variáveis:
#   POSTGREGO_PROJECT  prefixo da rede interna (default: postgrego)
#   MIGRATIONS_DIR     diretório das migrations  (default: migrations)
set -euo pipefail
cd "$(dirname "$0")/.."

CMD="${1:-up}"
DIR="${MIGRATIONS_DIR:-migrations}"
[[ "$DIR" = /* ]] || DIR="$PWD/$DIR"
IMG="postgres:17-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7"

env_val() {
  local key="$1" file=".env" line
  [[ -f "$file" ]] || return 0
  line="$(sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*//p" "$file" | tail -n 1)"
  line="${line%$'\r'}"
  line="${line%\"}"; line="${line#\"}"
  line="${line%\'}"; line="${line#\'}"
  printf '%s' "$line"
}

PROJECT="${POSTGREGO_PROJECT:-$(env_val POSTGREGO_PROJECT)}"
PROJECT="${PROJECT:-postgrego}"
NETWORK="${PROJECT}_net"

if [ ! -x "$PWD/bin/goose" ]; then
  echo "bin/goose ausente. Rode ./scripts/fetch-goose.sh (baixa com checksum)" >&2
  echo "ou baixe de https://github.com/pressly/goose/releases e salve como bin/goose." >&2
  exit 1
fi

exec docker run --rm \
  --network "$NETWORK" \
  -v "$DIR:/migrations:ro" \
  -v "$PWD/bin/goose:/usr/local/bin/goose:ro" \
  -v "$PWD/secrets/migrator_password:/run/secrets/migrator_password:ro" \
  --entrypoint /bin/sh \
  "$IMG" -c '
    set -e
    GOOSE_DRIVER=postgres
    GOOSE_DBSTRING="host=postgres port=5432 user=migrator dbname=postgres sslmode=disable password=$(cat /run/secrets/migrator_password)"
    export GOOSE_DRIVER GOOSE_DBSTRING
    exec /usr/local/bin/goose -dir /migrations "$@"
  ' sh "$CMD"
