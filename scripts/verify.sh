#!/usr/bin/env bash
# Verificação do cluster Postgrego (B2). Sai != 0 se algo estiver fora do padrão.
set -euo pipefail
cd "$(dirname "$0")/.."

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
# Mesmos defaults do docker-compose.yml: a verificação acompanha o ambiente em
# vez de exigir um locale fixo.
EXPECT_TZ="${POSTGREGO_TZ:-$(env_val POSTGREGO_TZ)}"; EXPECT_TZ="${EXPECT_TZ:-UTC}"
EXPECT_ICU="${POSTGREGO_ICU_LOCALE:-$(env_val POSTGREGO_ICU_LOCALE)}"; EXPECT_ICU="${EXPECT_ICU:-en-US}"
EXPECT_FTS="${POSTGREGO_FTS_CONFIG:-$(env_val POSTGREGO_FTS_CONFIG)}"; EXPECT_FTS="${EXPECT_FTS:-pg_catalog.english}"
fail=0

q() { docker exec -i "$C" psql -U postgres -d postgres -tAc "$1"; }

check() { # nome | esperado | obtido
  local nome="$1" esp="$2" got="$3"
  if [[ "$got" == "$esp" ]]; then
    printf '  %-46s %-12s OK\n' "$nome" "$got"
  else
    printf '  %-46s esperado=%s obtido=%s  FALHA\n' "$nome" "$esp" "$got"
    fail=$((fail+1))
  fi
}

contains() { # nome | esperado(substring) | obtido
  local nome="$1" esp="$2" got="$3"
  if [[ "$got" == *"$esp"* ]]; then
    printf '  %-46s %-12s OK\n' "$nome" "$esp"
  else
    printf '  %-46s esperado conter "%s" obtido=%s  FALHA\n' "$nome" "$esp" "$got"
    fail=$((fail+1))
  fi
}

echo "== container"
status=$(docker inspect -f '{{.State.Health.Status}}' "$C" 2>/dev/null || echo ausente)
check "healthcheck" "healthy" "$status"

echo "== servidor"
contains "versão" "17." "$(q 'show server_version')"
check    "data_checksums" "on"      "$(q 'show data_checksums')"
check    "password_encryption" "scram-sha-256" "$(q 'show password_encryption')"
contains "shared_preload_libraries" "pg_stat_statements" "$(q 'show shared_preload_libraries')"
check    "max_connections" "50"     "$(q 'show max_connections')"
check    "shared_buffers" "256MB"   "$(q 'show shared_buffers')"
check    "work_mem" "4MB"           "$(q 'show work_mem')"
check    "timezone" "$EXPECT_TZ" "$(q 'show timezone')"
check    "datlocprovider (i=ICU)" "i" "$(q "select datlocprovider from pg_database where datname='postgres'")"
check    "icu_locale" "$EXPECT_ICU" "$(q "select datlocale from pg_database where datname='postgres'")"
check    "default_text_search_config" "$EXPECT_FTS" "$(q 'show default_text_search_config')"

echo "== schemas"
for s in public core river extensions; do
  check "schema $s" "1" "$(q "select count(*) from pg_namespace where nspname='$s'")"
done
check "owner de public" "migrator" "$(q "select nspowner::regrole::text from pg_namespace where nspname='public'")"

echo "== roles"
check "role migrator" "t"     "$(q "select rolbypassrls from pg_roles where rolname='migrator'")"
check "role app_user (sem bypassrls)" "f" "$(q "select rolbypassrls from pg_roles where rolname='app_user'")"
check "role app_user (sem superuser)" "f" "$(q "select rolsuper from pg_roles where rolname='app_user'")"
check "role service_role" "t"  "$(q "select rolbypassrls from pg_roles where rolname='service_role'")"
check "role backup_role" "t"   "$(q "select rolbypassrls from pg_roles where rolname='backup_role'")"
check "backup_role em pg_read_all_data" "t" "$(q "select pg_has_role('backup_role','pg_read_all_data','member')")"

echo "== timeouts por role"
APP_CONF=$(q "select coalesce(array_to_string(rolconfig, ','), '') from pg_roles where rolname='app_user'")
MIG_CONF=$(q "select coalesce(array_to_string(rolconfig, ','), '') from pg_roles where rolname='migrator'")
SVC_CONF=$(q "select coalesce(array_to_string(rolconfig, ','), '') from pg_roles where rolname='service_role'")
BAC_CONF=$(q "select coalesce(array_to_string(rolconfig, ','), '') from pg_roles where rolname='backup_role'")
contains "app_user statement_timeout" "statement_timeout=5s" "$APP_CONF"
contains "app_user idle_in_transaction" "idle_in_transaction_session_timeout=10s" "$APP_CONF"
contains "app_user lock_timeout" "lock_timeout=2s" "$APP_CONF"
contains "migrator statement_timeout" "statement_timeout=0" "$MIG_CONF"
contains "service_role statement_timeout" "statement_timeout=15s" "$SVC_CONF"
contains "backup_role statement_timeout" "statement_timeout=0" "$BAC_CONF"

echo "== extensões"
for e in pg_stat_statements pgcrypto pg_trgm unaccent citext; do
  check "extensão $e" "1" "$(q "select count(*) from pg_extension where extname='$e'")"
done

echo "== privilégios"
check "PUBLIC não cria em public" "f" "$(q "select has_schema_privilege('public','public','CREATE')")"
check "app_user usa public" "t" "$(q "select has_schema_privilege('app_user','public','USAGE')")"
check "app_user NÃO cria em public" "f" "$(q "select has_schema_privilege('app_user','public','CREATE')")"
check "app_user NÃO acessa river" "f" "$(q "select has_schema_privilege('app_user','river','USAGE')")"
check "app_user usa core (USAGE p/ outbox e files)" "t" "$(q "select has_schema_privilege('app_user','core','USAGE')")"
check "app_user NÃO lê core.users" "f" "$(q "select has_table_privilege('app_user','core.users','SELECT')")"
contains "default ACL public p/ app_user" "app_user" "$(q "select defaclacl::text from pg_default_acl d join pg_namespace n on n.oid=d.defaclnamespace where n.nspname='public' and defaclobjtype='r'")"

echo
if [[ $fail -eq 0 ]]; then
  echo "RESULTADO: OK"
else
  echo "RESULTADO: $fail FALHA(S)"
  exit 1
fi
