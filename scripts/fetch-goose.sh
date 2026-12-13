#!/usr/bin/env bash
# fetch-goose.sh — baixa, verifica e instala o goose na versão fixada.
#
# O binário fica em bin/goose (diretório ignorado pelo Git; nunca é commitado).
# A versão e o SHA-256 vêm do release oficial (checksums.txt), então o artefato
# é reproduzível e auditável. Os releases do goose publicam binários crus
# (sem arquivo tar), por isso não há extração.
#
# Uso:
#   ./scripts/fetch-goose.sh
#   GOOSE_VERSION=v3.24.1 ./scripts/fetch-goose.sh
#
# Idempotente: se bin/goose já reporta a versão fixada e o carimbo de checksum
# confere, sai 0 sem tocar na rede.
set -euo pipefail

GOOSE_VERSION="${GOOSE_VERSION:-v3.24.1}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEST="$ROOT/bin/goose"
STAMP="$DEST.sha256"

log() { printf '%s\n' "$*" >&2; }
die() { printf 'erro: %s\n' "$*" >&2; exit 1; }

command -v curl >/dev/null 2>&1 || die "curl não encontrado"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum não encontrado"

# Idempotência: exige versão E carimbo de checksum. Um binário sem carimbo
# (ex.: baixado à mão) é substituído — não há como confiar nele.
if [[ -x "$DEST" && -f "$STAMP" ]]; then
  installed="$("$DEST" --version 2>&1 | head -n 1 || true)"
  stamped="$(cut -d' ' -f1 < "$STAMP")"
  actual="$(sha256sum "$DEST" | cut -d' ' -f1)"
  if [[ "$installed" == *"$GOOSE_VERSION"* && "$actual" == "$stamped" ]]; then
    log "goose $GOOSE_VERSION já instalado em bin/goose (checksum confere)"
    exit 0
  fi
  log "aviso: bin/goose não confere com o carimbo; reinstalando"
fi

os="$(uname -s)"
arch="$(uname -m)"
[[ "$os" == "Linux" ]] || die "plataforma não suportada: $os (apenas Linux)"
case "$arch" in
  x86_64 | amd64) asset="goose_linux_x86_64" ;;
  aarch64 | arm64) asset="goose_linux_arm64" ;;
  *) die "arquitetura não suportada: $arch (apenas amd64/arm64)" ;;
esac

base="https://github.com/pressly/goose/releases/download/${GOOSE_VERSION}"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/goose.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT

log "baixando goose $GOOSE_VERSION ($asset)"
curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-delay 2 \
  -o "$tmp/checksums.txt" "$base/checksums.txt" \
  || die "falha ao baixar checksums.txt"

expected="$(grep -E "  ${asset}\$" "$tmp/checksums.txt" | cut -d' ' -f1)"
[[ "$expected" =~ ^[0-9a-f]{64}$ ]] || die "checksum ausente/inválido para $asset"

curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-delay 2 \
  -o "$tmp/$asset" "$base/$asset" \
  || die "falha ao baixar $asset"

[[ -s "$tmp/$asset" ]] || die "artefato vazio: $asset"
printf '%s  %s\n' "$expected" "$tmp/$asset" | sha256sum -c - >/dev/null \
  || die "checksum não confere para $asset (download corrompido ou adulterado)"

mkdir -p "$ROOT/bin"
chmod 0755 "$tmp/$asset"
mv -f "$tmp/$asset" "$DEST"
printf '%s\n' "$expected" > "$STAMP"

log "instalado: bin/goose ($("$DEST" --version 2>&1 | head -n 1))"
