#!/usr/bin/env bash
# Teste de restore do Postgrego a partir de um dump .age.
# Sobe um Postgres descartável, restaura, compara catálogo e rowcounts.
#
# Todo o material em claro (dump decifrado, SQL/resultados de rowcounts e log do
# pg_restore) fica em um diretório temporário privado (mktemp -d, 0700) removido
# pelo trap, inclusive em falha.
#
# Uso: restore-test.sh [caminho/para/postgrego-*.dump.age]
#
# Variáveis:
#   AGE_KEY   chave privada age   (padrão: ~/.secrets/age-postgrego.key)
#   BACKUPS   diretório de dumps  (padrão: <repo>/backups)
#   PG_IMAGE  imagem do Postgres  (padrão: postgres:17-bookworm pinado por digest)
set -euo pipefail
umask 077

AGE_KEY="${AGE_KEY:-$HOME/.secrets/age-postgrego.key}"
BACKUPS="${BACKUPS:-$(cd "$(dirname "$0")/.." && pwd)/backups}"
PG_IMAGE="${PG_IMAGE:-postgres:17-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7}"
DUMP="${1:-$(ls -t "$BACKUPS"/postgrego-*.dump.age 2>/dev/null | head -1)}"
[[ -f "$DUMP" ]] || { echo "dump não encontrado: $DUMP" >&2; exit 1; }
[[ -f "$AGE_KEY" ]] || { echo "chave age ausente: $AGE_KEY" >&2; exit 1; }

STAMP="$(date +%Y%m%d-%H%M%S)"
TMPDIR="$(mktemp -d)"
TMPDUMP="$TMPDIR/restore.dump"
RC_SQL="$TMPDIR/rc.sql"
RC_DST="$TMPDIR/rc.dst"
RESTORE_LOG="$TMPDIR/pg_restore.log"
C="pg-restore-test-$STAMP"
DB="restore_test"
RC="${DUMP%.dump.age}.rowcounts.tsv"

cleanup() {
  docker rm -f "$C" >/dev/null 2>&1 || true
  rm -rf "$TMPDIR"
}
trap cleanup EXIT

echo "== dump: $DUMP ($(du -h "$DUMP" | cut -f1))"
age -d -i "$AGE_KEY" "$DUMP" > "$TMPDUMP"

echo "== subindo $C"
docker run -d --name "$C" --network none \
  -e POSTGRES_PASSWORD=restoretest -e POSTGRES_DB=postgres \
  "$PG_IMAGE" >/dev/null

for _ in $(seq 1 60); do
  if docker exec "$C" pg_isready -U postgres -d postgres >/dev/null 2>&1; then break; fi
  sleep 1
done
docker exec "$C" pg_isready -U postgres -d postgres >/dev/null
docker exec "$C" createdb -U postgres "$DB"
# As policies do dump referenciam roles do cluster; o container descartável
# começa sem elas. Criar sem login é suficiente para o pg_restore.
docker exec "$C" psql -U postgres -d postgres -v ON_ERROR_STOP=1 -c \
  "create role app_user nologin; create role service_role nologin bypassrls; create role migrator nologin; create role backup_role nologin;" >/dev/null
docker cp "$TMPDUMP" "$C:/tmp/dump"

echo "== restaurando"
docker exec "$C" pg_restore -U postgres -d "$DB" --no-owner --no-privileges -j 4 /tmp/dump \
  >"$RESTORE_LOG" 2>&1 || true
ERRORS=$(grep -c '^pg_restore: error' "$RESTORE_LOG" || true)
echo "   erros pg_restore: $ERRORS"

echo "== catálogo"
SRC_TAB=$(docker exec postgrego-postgres psql -U postgres -d postgres -At -c \
  "select count(*) from pg_tables where schemaname not in ('pg_catalog','information_schema') and schemaname not like 'pg_toast%'")
DST_TAB=$(docker exec "$C" psql -U postgres -d "$DB" -At -c \
  "select count(*) from pg_tables where schemaname not in ('pg_catalog','information_schema') and schemaname not like 'pg_toast%'")
SRC_POL=$(docker exec postgrego-postgres psql -U postgres -d postgres -At -c "select count(*) from pg_policies")
DST_POL=$(docker exec "$C" psql -U postgres -d "$DB" -At -c "select count(*) from pg_policies")
echo "   tabelas  origem=$SRC_TAB  restaurado=$DST_TAB"
echo "   policies origem=$SRC_POL  restaurado=$DST_POL"

BAD=0
if [ -f "$RC" ]; then
  echo "== rowcounts ($RC)"
  awk -F'\t' '{printf "select %c%s%c, count(*) from %s;\n", 39, $1, 39, $1}' "$RC" > "$RC_SQL"
  docker exec -i "$C" psql -U postgres -d "$DB" -At -F $'\t' -f - < "$RC_SQL" > "$RC_DST"
  awk -F'\t' '
    NR==FNR { a[$1]=$2; next }
    {
      if (!($1 in a)) { print "  SOBRA " $1; bad++; next }
      d = a[$1] - $2; if (d < 0) d = -d
      tol = int(a[$1] / 1000) + 5
      if (d > tol) { print "  DIF " $1 " esperado=" a[$1] " restaurado=" $2 " tol=" tol; bad++ }
      else if (d > 0) { print "  tolerado " $1 " esperado=" a[$1] " restaurado=" $2 }
    }
    END { print "  comparadas=" length(a) " divergentes=" bad+0; exit (bad>0) }
  ' "$RC" "$RC_DST" || BAD=1
else
  echo "   aviso: rowcounts.tsv não encontrado; comparando só catálogo"
fi

if [ "$SRC_TAB" != "$DST_TAB" ] || [ "$SRC_POL" != "$DST_POL" ]; then
  echo "RESULTADO: FALHA (catálogo divergente)" >&2
  exit 1
fi
if [ "$ERRORS" -gt 0 ] || [ "$BAD" -ne 0 ]; then
  echo "RESULTADO: FALHA (erros=$ERRORS rowcounts=$BAD)" >&2
  tail -20 "$RESTORE_LOG" >&2 || true
  exit 1
fi
echo "RESULTADO: OK"
