#!/usr/bin/env bash
# Backup lógico do Postgrego: pg_dump com backup_role + age.
# Complementa o snapshot forense: aqui é o backup recorrente do banco novo.
#
# O dump em claro vai para um arquivo temporário privado (0600, criado por
# mktemp no mesmo filesystem) e é removido pelo trap mesmo em falha; nunca
# resta um `postgrego-*.dump` em claro.
#
# Variáveis:
#   BACKUP_DIR    diretório de saída           (padrão: $PWD/backups)
#   AGE_KEY       chave privada age            (padrão: ~/.secrets/age-postgrego.key)
#   AGE_PUB       chave pública age            (padrão: <AGE_KEY sem .key>.pub)
#   PG_CONTAINER  container do Postgres        (padrão: postgrego-postgres)
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."

STAMP="$(date +%Y%m%d-%H%M)"
BACKUP_DIR="${BACKUP_DIR:-$PWD/backups}"
AGE_KEY="${AGE_KEY:-$HOME/.secrets/age-postgrego.key}"
AGE_PUB="${AGE_PUB:-${AGE_KEY%.key}.pub}"
PG_CONTAINER="${PG_CONTAINER:-postgrego-postgres}"

OUT="$BACKUP_DIR/postgrego-$STAMP.dump.age"

[[ -f "$AGE_KEY" ]] || { echo "chave age privada ausente: $AGE_KEY" >&2; exit 1; }
[[ -s "$AGE_PUB" ]] || { echo "chave age pública ausente ou vazia: $AGE_PUB" >&2; exit 1; }
mkdir -p "$BACKUP_DIR"

# Temporário no mesmo filesystem de BACKUP_DIR (evita cópia entre filesystems).
TMPDUMP="$(mktemp "$BACKUP_DIR/.pgdump.XXXXXX")"
trap 'rm -f "$TMPDUMP"' EXIT

docker exec "$PG_CONTAINER" pg_dump -U backup_role -d postgres -Fc -Z 6 \
  > "$TMPDUMP"

age -r "$(cat "$AGE_PUB")" -o "$OUT" "$TMPDUMP"
sha256sum "$OUT" > "$OUT.sha256"
rm -f "$TMPDUMP"
trap - EXIT

# Contagens exatas por tabela no momento do dump (para o restore test).
# Best-effort: uma falha aqui não invalida o backup do banco.
if TABLES_SQL=$(docker exec "$PG_CONTAINER" psql -U postgres -d postgres -At -c "
  select string_agg(
    format('select %L as tabela, count(*)::bigint as n from %I.%I',
           schemaname || '.' || relname, schemaname, relname),
    ' union all ')
  from pg_stat_user_tables
  where schemaname not in ('pg_catalog','information_schema') and schemaname not like 'pg_toast%'
"); then
  if [ -n "$TABLES_SQL" ]; then
    docker exec "$PG_CONTAINER" psql -U postgres -d postgres -At -F $'\t' -c "$TABLES_SQL" \
      > "$BACKUP_DIR/postgrego-$STAMP.rowcounts.tsv" || echo "aviso: rowcounts falhou" >&2
  fi
else
  echo "aviso: não foi possível listar tabelas para rowcounts" >&2
fi

# Retenção: backups cifrados e rowcounts com 30 dias.
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'postgrego-*.dump.age' -mtime +30 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'postgrego-*.dump.age.sha256' -mtime +30 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'postgrego-*.rowcounts.tsv' -mtime +30 -delete

# Segurança: dump em claro de execução antiga (ou interrompida) não deve ficar.
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'postgrego-*.dump' -mtime +1 -delete
# Mesmo para temporários órfãos de versões anteriores deste script.
find "$BACKUP_DIR" -maxdepth 1 -type f -name '.pgdump.*' -mtime +1 -delete

echo "backup: $OUT ($(du -h "$OUT" | cut -f1))"
