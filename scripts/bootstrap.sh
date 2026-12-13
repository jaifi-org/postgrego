#!/usr/bin/env bash
# Bootstrap idempotente de um clone limpo do Postgrego.
#
# Faz, na ordem em que as dependências exigem:
#   1. confere docker + docker compose;
#   2. cria ./secrets (0600) e ./secrets-api (0440/uid 65532) com os segredos
#      que faltarem (nunca sobrescreve um segredo existente);
#   3. copia .env.example para .env se ainda não existir;
#   4. cria os volumes externos <projeto>_pgdata/<projeto>_storage (uma vez) e
#      ajusta o owner do storage para 65532 (uid do core-api nonroot);
#   5. baixa o goose (scripts/fetch-goose.sh, se existir);
#   6. sobe o Postgres, espera o healthcheck e aplica as migrations;
#   7. builda/sobe o core-api e espera /health;
#   8. cria o primeiro admin e imprime as credenciais UMA vez.
#
# Pode rodar quantas vezes quiser: segredos e volumes existentes são mantidos e
# nunca há `down -v`. Nenhum dado é apagado.
#
# Uso:
#   ./scripts/bootstrap.sh
#   POSTGREGO_PROJECT=meu POSTGREGO_PORT=8081 ./scripts/bootstrap.sh
#
# Variáveis lidas do ambiente ou do .env (o ambiente vence):
#   POSTGREGO_PROJECT, POSTGREGO_PORT, POSTGREGO_ADMIN_EMAIL,
#   POSTGREGO_ADMIN_PASSWORD.
set -euo pipefail
cd "$(dirname "$0")/.."

PROJECT_DEFAULT="postgrego"
PG_IMAGE="postgres:17-bookworm@sha256:1eff563f6c868b9b433566e9f3cf6e5c79fbd3b95bf70ec7277d376cdbfc50d7"

log()  { printf '==> %s\n' "$*"; }
warn() { printf 'aviso: %s\n' "$*" >&2; }
die()  { printf 'erro: %s\n' "$*" >&2; exit 1; }

# Lê KEY=valor do .env sem executar o arquivo como shell.
env_val() {
  local key="$1" file=".env" line
  [[ -f "$file" ]] || return 0
  line="$(sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*//p" "$file" | tail -n 1)"
  line="${line%$'\r'}"
  line="${line%\"}"; line="${line#\"}"
  line="${line%\'}"; line="${line#\'}"
  printf '%s' "$line"
}

# ---------------------------------------------------------------------------
# 0. Ferramentas
# ---------------------------------------------------------------------------
command -v docker >/dev/null 2>&1 || die "docker não encontrado no PATH"
docker info >/dev/null 2>&1 || die "sem acesso ao daemon do Docker (rode como root ou no grupo docker)"

if docker compose version >/dev/null 2>&1; then
  COMPOSE=(docker compose)
elif command -v docker-compose >/dev/null 2>&1; then
  COMPOSE=(docker-compose)
else
  die "docker compose (v2) ou docker-compose não encontrado"
fi
compose() { "${COMPOSE[@]}" "$@"; }

command -v curl >/dev/null 2>&1 || die "curl não encontrado (necessário para o healthcheck do core-api)"

PROJECT="${POSTGREGO_PROJECT:-$(env_val POSTGREGO_PROJECT)}"
PROJECT="${PROJECT:-$PROJECT_DEFAULT}"
PORT="${POSTGREGO_PORT:-$(env_val POSTGREGO_PORT)}"
PORT="${PORT:-8080}"
VOL_PGDATA="${PROJECT}_pgdata"
VOL_STORAGE="${PROJECT}_storage"
PG_CONTAINER="${PROJECT}-postgres"

# Aviso de divergência: variáveis exportadas nesta execução não são gravadas
# no .env. Quem rodar outro comando depois sem exportar verá o valor do .env.
env_project="$(env_val POSTGREGO_PROJECT)"
if [[ -n "$env_project" && "${POSTGREGO_PROJECT:-}" != "" && "$env_project" != "$POSTGREGO_PROJECT" ]]; then
  warn "POSTGREGO_PROJECT=$POSTGREGO_PROJECT difere do .env ($env_project); edite o .env para tornar o valor permanente."
fi

log "projeto: $PROJECT (containers ${PROJECT}-postgres/${PROJECT}-core-api, porta 127.0.0.1:$PORT)"

# ---------------------------------------------------------------------------
# 1. Segredos
# ---------------------------------------------------------------------------
umask 077

# 48 caracteres alfanuméricos (~285 bits de entropia) — sem '/', '+' ou '='
# para não quebrar DSN/psql/env.
gen_secret() {
  head -c 48 /dev/urandom | base64 | tr -d '\n/+=' | head -c 48
}

ensure_secret() { # arquivo [bytes_minimos]
  local f="$1" min="${2:-1}"
  mkdir -p "$(dirname "$f")"
  if [[ ! -s "$f" ]]; then
    gen_secret > "$f"
    log "segredo criado: $f"
  fi
  chmod 600 "$f"
  if (( $(tr -d '\r\n' < "$f" | wc -c) < min )); then
    die "$f tem menos de ${min} bytes; apague o arquivo para regenerar (invalida sessões/chaves)"
  fi
}

ensure_empty_file() {
  local f="$1"
  mkdir -p "$(dirname "$f")"
  [[ -e "$f" ]] || : > "$f"
  chmod 600 "$f"
}

log "segredos do Postgres/migrations"
for n in postgres migrator app_user service_role backup_role; do
  ensure_secret "secrets/${n}_password"
done

log "segredos do core-api"
ensure_secret secrets/jwt_secret 32
ensure_secret secrets/service_key 32
ensure_empty_file secrets/google_client_secret
ensure_empty_file secrets/smtp_password

mkdir -p secrets-api

sync_secret() { # nome — copia de secrets/ para secrets-api/ se faltar/vazio
  local n="$1"
  if [[ ! -e "secrets-api/$n" ]]; then
    cp "secrets/$n" "secrets-api/$n"
  elif [[ ! -s "secrets-api/$n" && -s "secrets/$n" ]]; then
    cp "secrets/$n" "secrets-api/$n"
  fi
}

for n in app_user_password service_role_password jwt_secret service_key google_client_secret smtp_password; do
  sync_secret "$n"
done

# O core-api roda como nonroot (uid/gid 65532) e lê os arquivos do bind mount.
# Como root dá para aplicar 0440 65532:65532 (o esperado pelo Compose). Sem
# root, 0444 funciona porque qualquer uid consegue ler.
if [[ "$(id -u)" -eq 0 ]]; then
  chown -R 65532:65532 secrets-api
  chmod 750 secrets-api
  chmod 440 secrets-api/*
else
  chmod 755 secrets-api
  chmod 444 secrets-api/*
  warn "sem root: secrets-api ficou 0444 (sem owner 65532). Se o core-api não iniciar por permissão, rode este script como root."
fi

# secrets/ contém todas as senhas: 0700 no diretório e 0600 nos arquivos.
# O entrypoint do Postgres roda o init/ como uid 999 (usuário postgres), então
# as senhas do banco precisam pertencer a esse uid para serem lidas.
if [[ "$(id -u)" -eq 0 ]]; then
  chown 999:999 secrets/*_password
  chmod 600 secrets/*_password
else
  # Sem root não dá para chownar para 999; 0644 mantém o init funcionando.
  chmod 644 secrets/*_password
  warn "sem root: secrets/*_password ficou 0644 para o init do Postgres (uid 999). Rode como root para 0600."
fi
chmod 700 secrets

# ---------------------------------------------------------------------------
# 2. .env
# ---------------------------------------------------------------------------
if [[ ! -f .env ]]; then
  cp .env.example .env
  chmod 600 .env
  log ".env criado a partir de .env.example"
else
  chmod 600 .env
fi

# ---------------------------------------------------------------------------
# 3. Volumes externos (proteção contra `docker compose down -v`)
# ---------------------------------------------------------------------------
for v in "$VOL_PGDATA" "$VOL_STORAGE"; do
  if docker volume inspect "$v" >/dev/null 2>&1; then
    log "volume existente: $v"
  else
    docker volume create "$v" >/dev/null
    log "volume criado: $v"
  fi
done

# Volume novo nasce root:root; o core-api nonroot não consegue criar buckets.
# Container descartável só para o chown (nada é montado do host além do volume).
log "ajustando owner do storage (65532:65532)"
if ! docker run --rm -v "$VOL_STORAGE:/data" --entrypoint chown alpine:latest -R 65532:65532 /data; then
  warn "alpine indisponível; usando a imagem pinada do Postgres para o chown"
  docker run --rm -v "$VOL_STORAGE:/data" --entrypoint chown "$PG_IMAGE" -R 65532:65532 /data
fi

# ---------------------------------------------------------------------------
# 4. Goose
# ---------------------------------------------------------------------------
if [[ -f scripts/fetch-goose.sh ]]; then
  log "verificando goose (scripts/fetch-goose.sh)"
  bash scripts/fetch-goose.sh
fi
if [[ ! -x bin/goose ]]; then
  die "bin/goose ausente. Rode scripts/fetch-goose.sh ou baixe de https://github.com/pressly/goose/releases e salve como bin/goose."
fi

# ---------------------------------------------------------------------------
# 5. Postgres + migrations
# ---------------------------------------------------------------------------
wait_healthy() { # container [segundos]
  local c="$1" limit="${2:-180}" st
  local deadline=$((SECONDS + limit))
  while (( SECONDS < deadline )); do
    st="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$c" 2>/dev/null || true)"
    case "$st" in
      healthy) return 0 ;;
      unhealthy|exited|dead) return 1 ;;
    esac
    sleep 2
  done
  return 1
}

wait_http() { # url [segundos]
  local url="$1" limit="${2:-180}" code i
  for ((i = 0; i < limit; i += 2)); do
    code="$(curl -sS -o /dev/null -m 2 -w '%{http_code}' "$url" 2>/dev/null || true)"
    [[ "$code" == "200" ]] && return 0
    sleep 2
  done
  return 1
}

log "subindo Postgres"
compose up -d postgres
if ! wait_healthy "$PG_CONTAINER" 180; then
  compose logs --tail=80 postgres >&2 || true
  die "Postgres não ficou healthy em 180s (veja: docker logs $PG_CONTAINER)"
fi
log "Postgres healthy"

log "aplicando migrations"
./scripts/migrate.sh up

# ---------------------------------------------------------------------------
# 6. core-api
# ---------------------------------------------------------------------------
log "buildando e subindo core-api"
compose --profile api up -d --build

if ! wait_http "http://127.0.0.1:${PORT}/health" 180; then
  compose --profile api logs --tail=80 core-api >&2 || true
  die "core-api não respondeu 200 em http://127.0.0.1:${PORT}/health (veja: docker logs ${PROJECT}-core-api)"
fi
log "core-api healthy em http://127.0.0.1:${PORT}"

# ---------------------------------------------------------------------------
# 7. Primeiro admin
# ---------------------------------------------------------------------------
log "criando/verificando o primeiro administrador"
POSTGREGO_PROJECT="$PROJECT" POSTGREGO_PORT="$PORT" ./scripts/bootstrap-admin.sh

log "pronto"
printf '    API:     http://127.0.0.1:%s/health\n' "$PORT"
printf '    psql:    ./scripts/pg.sh psql\n'
printf '    logs:    ./scripts/pg.sh logs\n'
printf '    parar:   ./scripts/pg.sh down   (volumes preservados)\n'
