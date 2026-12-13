#!/usr/bin/env bash
# ci-integration.sh — Postgres 17 descartável + init/ + migrations/ + testes.
#
# Sobe um container efêmero (nome aleatório, porta local, segredos temporários),
# roda o bootstrap de init/, aplica as migrations com o goose e executa os
# testes de integração do core-api com CORE_TEST_DSN.
#
# Não usa nenhum volume, container ou segredo de produção. O trap remove tudo.
#
# Uso local/CI:
#   ./scripts/fetch-goose.sh
#   ./scripts/ci-integration.sh
#   CI_PG_PORT=55433 ./scripts/ci-integration.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Mesmo digest do docker-compose.yml (Postgres 17 pinado).
PG_IMAGE="postgres:17-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7"
PORT="${CI_PG_PORT:-55432}"
NAME="postgrego-ci-$$"

log() { printf '%s\n' "$*" >&2; }
die() { printf 'erro: %s\n' "$*" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || die "docker não encontrado"
command -v go >/dev/null 2>&1 || die "go não encontrado"

if [[ ! -x "$ROOT/bin/goose" ]]; then
  "$ROOT/scripts/fetch-goose.sh"
fi

random_secret() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 24
  else
    od -An -tx1 -N32 /dev/urandom | tr -d ' \n'
  fi
}

secrets="$(mktemp -d "${TMPDIR:-/tmp}/postgrego-ci.XXXXXX")"
# O entrypoint oficial roda o init como usuário postgres (uid 999): o diretório
# e os arquivos precisam ser legíveis dentro do container. São temporários.
chmod 0755 "$secrets"

cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  rm -rf "$secrets"
}
trap cleanup EXIT

for s in postgres_password migrator_password app_user_password \
  service_role_password backup_role_password; do
  random_secret > "$secrets/$s"
  chmod 0444 "$secrets/$s"
done

log "subindo $PG_IMAGE em 127.0.0.1:$PORT"
# pg_stat_statements precisa estar pré-carregado para o CREATE EXTENSION do
# bootstrap. ICU/pt-BR espelha o docker-compose.yml.
docker run -d --name "$NAME" \
  -p "127.0.0.1:${PORT}:5432" \
  -e POSTGRES_DB=postgres \
  -e POSTGRES_USER=postgres \
  -e POSTGRES_PASSWORD_FILE=/run/secrets/postgres_password \
  -e POSTGRES_INITDB_ARGS="--encoding=UTF8 --locale-provider=icu --icu-locale=en-US --data-checksums" \
  -v "$ROOT/init:/docker-entrypoint-initdb.d:ro" \
  -v "$secrets:/run/secrets:ro" \
  "$PG_IMAGE" \
  postgres -c shared_preload_libraries=pg_stat_statements >/dev/null

# Espera o bootstrap E o servidor definitivo. O entrypoint oficial sobe um
# servidor temporário para rodar o initdb/init scripts, derruba e sobe o real:
# por isso exigimos as DUAS mensagens de "ready" nos logs, além das roles.
ready=""
for _ in $(seq 1 120); do
  if [[ "$(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null || echo false)" != "true" ]]; then
    log "--- docker logs (últimas 60 linhas) ---"
    docker logs "$NAME" 2>&1 | tail -n 60 >&2 || true
    die "container encerrou durante o init (bootstrap com falha)"
  fi
  starts="$(docker logs "$NAME" 2>&1 | grep -c 'database system is ready to accept connections' || true)"
  if [[ "${starts:-0}" -ge 2 ]]; then
    roles="$(docker exec "$NAME" psql -U postgres -d postgres -tAc \
      "select 1 from pg_roles where rolname = 'service_role'" 2>/dev/null || true)"
    if [[ "$roles" == "1" ]]; then
      ready="yes"
      break
    fi
  fi
  sleep 1
done
if [[ -z "$ready" ]]; then
  log "--- docker logs (últimas 60 linhas) ---"
  docker logs "$NAME" 2>&1 | tail -n 60 >&2 || true
  die "postgres não ficou pronto (bootstrap/init com falha)"
fi

log "aplicando migrations com bin/goose"
goose_up() {
  GOOSE_DRIVER=postgres \
  GOOSE_DBSTRING="host=127.0.0.1 port=${PORT} user=migrator dbname=postgres sslmode=disable password=$(cat "$secrets/migrator_password")" \
    "$ROOT/bin/goose" -dir "$ROOT/migrations" up
}
for attempt in 1 2 3; do
  if goose_up; then
    break
  fi
  [[ "$attempt" -eq 3 ]] && die "goose falhou após 3 tentativas"
  log "goose falhou (tentativa $attempt); repetindo em 3s"
  sleep 3
done

# Os testes abrem os pools app_user e service_role com a mesma DSN
# (internal/db.Open), então a DSN precisa de BYPASSRLS: service_role.
CORE_TEST_DSN="postgres://service_role:$(cat "$secrets/service_role_password")@127.0.0.1:${PORT}/postgres?sslmode=disable"
export CORE_TEST_DSN

log "rodando go test ./... (core-api) com CORE_TEST_DSN"
cd "$ROOT/core-api"
go test ./...
log "integração OK"
