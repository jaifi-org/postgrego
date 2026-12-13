#!/usr/bin/env bash
# Bootstrap do cluster Postgrego. Roda UMA vez, na primeira inicialização.
# Responsabilidade: roles, schemas, extensões, privilégios padrão e timeouts.
# Tabelas são criadas por migrations (goose), nunca aqui.
#
# As senhas das roles são lidas dos arquivos em /run/secrets e passadas ao psql
# por um arquivo temporário 0600 com \set — nunca pela linha de comando (argv).
set -euo pipefail
umask 077

read_secret() {
  local f="/run/secrets/$1"
  [[ -r "$f" ]] || { echo "segredo ausente: $f" >&2; exit 1; }
  cat "$f"
}

sql_escape() { printf '%s' "$1" | sed "s/'/''/g"; }

TMP_SQL="$(mktemp /tmp/postgrego-bootstrap.XXXXXX.sql)"
chmod 600 "$TMP_SQL"
trap 'rm -f "$TMP_SQL"' EXIT

{
  printf "%s\n" "\\set migrator_pw '$(sql_escape "$(read_secret migrator_password)")'"
  printf "%s\n" "\\set app_pw '$(sql_escape "$(read_secret app_user_password)")'"
  printf "%s\n" "\\set service_pw '$(sql_escape "$(read_secret service_role_password)")'"
  printf "%s\n" "\\set backup_pw '$(sql_escape "$(read_secret backup_role_password)")'"
} > "$TMP_SQL"

psql -v ON_ERROR_STOP=1 \
  --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  -f "$TMP_SQL" \
  -f /docker-entrypoint-initdb.d/sql/01-bootstrap.sql
