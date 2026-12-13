#!/usr/bin/env bash
# Cria o primeiro administrador do Postgrego via API (service key).
#
# POST /admin/users com create_tenant=true e role=owner cria o usuário e um
# tenant próprio. Se o e-mail já existir (HTTP 409), não faz nada e sai 0.
#
# Uso:
#   ./scripts/bootstrap-admin.sh
#   POSTGREGO_ADMIN_EMAIL=eu@exemplo.com POSTGREGO_ADMIN_PASSWORD='...' \
#     ./scripts/bootstrap-admin.sh
#
# Sem POSTGREGO_ADMIN_PASSWORD, gera uma senha aleatória. A senha é impressa
# uma única vez e não é gravada em nenhum arquivo do repositório.
set -euo pipefail
cd "$(dirname "$0")/.."

log()  { printf '==> %s\n' "$*"; }
die()  { printf 'erro: %s\n' "$*" >&2; exit 1; }

env_val() {
  local key="$1" file=".env" line
  [[ -f "$file" ]] || return 0
  line="$(sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*//p" "$file" | tail -n 1)"
  line="${line%$'\r'}"
  line="${line%\"}"; line="${line#\"}"
  line="${line%\'}"; line="${line#\'}"
  printf '%s' "$line"
}

PORT="${POSTGREGO_PORT:-$(env_val POSTGREGO_PORT)}"
PORT="${PORT:-8080}"
PROJECT="${POSTGREGO_PROJECT:-$(env_val POSTGREGO_PROJECT)}"
PROJECT="${PROJECT:-postgrego}"
EMAIL="${POSTGREGO_ADMIN_EMAIL:-$(env_val POSTGREGO_ADMIN_EMAIL)}"
EMAIL="${EMAIL:-admin@example.com}"
PASSWORD="${POSTGREGO_ADMIN_PASSWORD:-$(env_val POSTGREGO_ADMIN_PASSWORD)}"
GENERATED=0

if [[ -z "$PASSWORD" ]]; then
  PASSWORD="$(head -c 36 /dev/urandom | base64 | tr -d '\n/+=' | head -c 24)"
  GENERATED=1
fi
[[ ${#PASSWORD} -ge 8 ]] || die "POSTGREGO_ADMIN_PASSWORD precisa de ao menos 8 caracteres"
[[ "$EMAIL" == *@* ]] || die "POSTGREGO_ADMIN_EMAIL inválido: $EMAIL"

KEY_FILE="secrets-api/service_key"
[[ -s "$KEY_FILE" ]] || KEY_FILE="secrets/service_key"
[[ -r "$KEY_FILE" ]] || die "$KEY_FILE ausente; rode ./scripts/bootstrap.sh primeiro"
SERVICE_KEY="$(tr -d '\r\n' < "$KEY_FILE")"
[[ ${#SERVICE_KEY} -ge 32 ]] || die "$KEY_FILE tem menos de 32 bytes"

# JSON: escapa barra invertida e aspas; quebras de linha não são aceitas.
json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/ }"
  s="${s//$'\r'/ }"
  printf '%s' "$s"
}

BODY="$(printf '{"email":"%s","password":"%s","create_tenant":true,"role":"owner","name":"Admin"}' \
  "$(json_escape "$EMAIL")" "$(json_escape "$PASSWORD")")"

TMP="$(mktemp "${TMPDIR:-/tmp}/postgrego-admin.XXXXXX")"
trap 'rm -f "$TMP"' EXIT

command -v curl >/dev/null 2>&1 || die "curl não encontrado"

log "POST http://127.0.0.1:${PORT}/admin/users ($EMAIL)"
CODE="$(printf '%s' "$BODY" | curl -sS --max-time 15 \
  -o "$TMP" -w '%{http_code}' \
  -H "Authorization: Bearer $SERVICE_KEY" \
  -H 'Content-Type: application/json' \
  --data-binary @- \
  "http://127.0.0.1:${PORT}/admin/users")" || die "não foi possível falar com o core-api em 127.0.0.1:${PORT} (container ${PROJECT}-core-api de pé?)"

case "$CODE" in
  201)
    printf '\n'
    printf 'Administrador criado. Guarde a senha agora: ela não é armazenada.\n'
    printf '  e-mail: %s\n' "$EMAIL"
    printf '  senha:  %s\n' "$PASSWORD"
    if [[ "$GENERATED" -eq 1 ]]; then
      printf '  (senha gerada aleatoriamente; para trocar, use POST /auth/password)\n'
    fi
    ;;
  409)
    printf 'admin já existe: %s (nada a fazer)\n' "$EMAIL"
    ;;
  *)
    cat "$TMP" >&2
    printf '\n' >&2
    die "POST /admin/users retornou HTTP $CODE"
    ;;
esac
