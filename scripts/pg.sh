#!/usr/bin/env bash
# Atalhos operacionais do Postgrego.
set -euo pipefail
cd "$(dirname "$0")/.."

CMD="${1:-help}"; shift || true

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
C="${PROJECT}-postgres"

if docker compose version >/dev/null 2>&1; then
  COMPOSE=(docker compose)
elif command -v docker-compose >/dev/null 2>&1; then
  COMPOSE=(docker-compose)
else
  echo "erro: docker compose não encontrado" >&2
  exit 1
fi
compose() { "${COMPOSE[@]}" "$@"; }

case "$CMD" in
  up)        compose --profile api up -d && compose --profile api ps ;;
  up-db)     compose up -d postgres && compose ps postgres ;;
  up-api)    compose --profile api up -d --build core-api && compose --profile api ps core-api ;;
  down)      compose --profile api down ;;
  restart)   compose restart postgres ;;
  logs)      compose logs -f --tail=100 "${1:-postgres}" ;;
  psql)      docker exec -it "$C" psql -U postgres -d postgres "$@" ;;
  psql-app)  docker exec -it "$C" psql -U app_user -d postgres "$@" ;;
  psql-mig)  docker exec -it "$C" psql -U migrator -d postgres "$@" ;;
  verify)    ./scripts/verify.sh ;;
  dump)      ./scripts/backup.sh ;;
  *)
    cat <<EOF
uso: ./scripts/pg.sh <comando>

  up         sobe Postgres + core-api (profile api)
  up-db      sobe só o Postgres
  up-api     builda e sobe só o core-api
  down       derruba a stack (mantém volumes)
  restart    reinicia o postgres
  logs [svc] acompanha logs (default: postgres)
  psql       psql como superusuário
  psql-app   psql como app_user
  psql-mig   psql como migrator
  verify     roda a verificação de configuração
  dump       backup lógico cifrado

projeto atual: $PROJECT (container $C)
EOF
    ;;
esac
