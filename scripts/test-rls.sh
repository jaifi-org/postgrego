#!/usr/bin/env bash
# Teste de isolamento do schema core (adaptação do teste 1 da RFC).
# Verifica: privilégios mínimos, RLS de outbox, GUC vazio e BYPASSRLS do service_role.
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
C="${PG_CONTAINER:-${PROJECT}-postgres}"
fail=0
pass() { printf '  %-58s OK\n' "$1"; }
bad()  { printf '  %-58s FALHA: %s\n' "$1" "$2"; fail=$((fail+1)); }

# A senha nunca passa pelo argv do host: o container lê o próprio arquivo em
# /run/secrets e exporta PGPASSWORD apenas para o processo do psql.
mig() { docker exec -i "$C" sh -c 'PGPASSWORD="$(cat /run/secrets/migrator_password)" psql -U migrator -d postgres -tA -q -v ON_ERROR_STOP=1 -c "$1"' sh "$1"; }
app() { docker exec -i "$C" sh -c 'PGPASSWORD="$(cat /run/secrets/app_user_password)" psql -U app_user -d postgres -tA -q -c "$1"' sh "$1"; }
svc() { docker exec -i "$C" sh -c 'PGPASSWORD="$(cat /run/secrets/service_role_password)" psql -U service_role -d postgres -tA -q -c "$1"' sh "$1"; }

echo "== preparando tenants"
T1=$(mig "insert into core.tenants (slug,name) values ('teste-a','Teste A') on conflict (slug) do update set name=excluded.name returning id")
T2=$(mig "insert into core.tenants (slug,name) values ('teste-b','Teste B') on conflict (slug) do update set name=excluded.name returning id")
echo "  T1=$T1 T2=$T2"

echo "== app_user: privilégios mínimos"
out=$(app "select count(*) from core.users" 2>&1) && bad "app_user lê core.users" "deveria falhar" || pass "app_user não lê core.users"
out=$(app "select count(*) from core.api_keys" 2>&1) && bad "app_user lê core.api_keys" "deveria falhar" || pass "app_user não lê core.api_keys"
out=$(app "select count(*) from core.outbox" 2>&1) && bad "app_user lê core.outbox" "deveria falhar" || pass "app_user não lê core.outbox"
out=$(app "select count(*) from core.tenant_secrets" 2>&1) && bad "app_user lê core.tenant_secrets" "deveria falhar" || pass "app_user não lê core.tenant_secrets"

echo "== app_user: outbox com RLS"
out=$(app "set app.tenant_id='$T1'; insert into core.outbox (tenant_id,topic,payload) values ('$T1','teste','{}')" 2>&1) \
  && pass "insere outbox do próprio tenant" || bad "insere outbox do próprio tenant" "$out"
out=$(app "set app.tenant_id='$T1'; insert into core.outbox (tenant_id,topic,payload) values ('$T2','teste','{}')" 2>&1) \
  && bad "insere outbox de outro tenant" "deveria ser barrado pela policy" || pass "não insere outbox de outro tenant"
out=$(app "insert into core.outbox (tenant_id,topic,payload) values ('$T1','teste','{}')" 2>&1) \
  && bad "insere sem app.tenant_id (GUC vazio)" "deveria ser barrado" || pass "não insere com GUC vazio"

echo "== app_user: files filtrado"
out=$(app "set app.tenant_id='$T1'; select count(*) from core.files" 2>&1) \
  && pass "files do próprio tenant (0 linhas)" || bad "files do próprio tenant" "$out"
out=$(app "select count(*) from core.files" 2>&1)
[[ "$out" == "0" ]] && pass "files sem GUC retorna 0 linhas" || bad "files sem GUC" "esperado 0, obtido: $out"

echo "== service_role"
out=$(svc "select count(*) from core.users" 2>&1) && pass "service_role lê core.users" || bad "service_role lê core.users" "$out"
out=$(svc "select count(*) from core.tenants" 2>&1) && pass "service_role lê core.tenants" || bad "service_role lê core.tenants" "$out"

echo "== RLS habilitado e forçado em core"
n=$(mig "select count(*) from pg_class c join pg_namespace n on n.oid=c.relnamespace where n.nspname='core' and c.relkind='r' and not c.relispartition and (not c.relrowsecurity or not c.relforcerowsecurity)")
[[ "$n" == "0" ]] && pass "todas as tabelas de core com ENABLE+FORCE RLS" || bad "RLS em core" "$n tabela(s) sem force"

# limpeza: os tenants de teste não devem persistir
mig "delete from core.tenants where slug in ('teste-a','teste-b')" >/dev/null 2>&1 || true

echo
if [[ $fail -eq 0 ]]; then echo "RESULTADO: OK"; else echo "RESULTADO: $fail FALHA(S)"; exit 1; fi
