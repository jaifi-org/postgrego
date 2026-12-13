#!/usr/bin/env bash
# Backup do volume postgrego_storage (BlobStore local).
# Tar + zstd + age. Retenção local: 7 diários + 4 semanais + 3 mensais.
# Offsite não configurado (decisão de 11/12/2026: manter local por enquanto).
#
# O tar em claro vai para um diretório temporário privado (mktemp -d, 0700) e
# é removido pelo trap mesmo em falha. Nunca é gravado em backups/.
#
# Variáveis:
#   BACKUP_DIR  diretório de saída   (padrão: $PWD/backups)
#   AGE_KEY     chave privada age    (padrão: ~/.secrets/age-postgrego.key)
#   AGE_PUB     chave pública age    (padrão: <AGE_KEY sem .key>.pub)
#   SRC         diretório de origem  (padrão: volume Docker postgrego_storage)
#   TMPDIR      base do temporário   (padrão: /tmp)
#
# Requer root para ler /var/lib/docker/volumes/... (ou ajuste SRC).
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."

STAMP="$(date +%Y%m%d-%H%M)"
BACKUP_DIR="${BACKUP_DIR:-$PWD/backups}"
AGE_KEY="${AGE_KEY:-$HOME/.secrets/age-postgrego.key}"
AGE_PUB="${AGE_PUB:-${AGE_KEY%.key}.pub}"
SRC="${SRC:-/var/lib/docker/volumes/postgrego_storage/_data}"

[[ -d "$SRC" ]] || { echo "storage ausente: $SRC (rode como root ou ajuste SRC)" >&2; exit 1; }
[[ -f "$AGE_KEY" ]] || { echo "chave age privada ausente: $AGE_KEY" >&2; exit 1; }
[[ -s "$AGE_PUB" ]] || { echo "chave age pública ausente ou vazia: $AGE_PUB" >&2; exit 1; }
mkdir -p "$BACKUP_DIR"

TMPDIR="$(mktemp -d "${TMPDIR:-/tmp}/postgrego-storage.XXXXXX")"
TMP="$TMPDIR/storage.tar.zst"
trap 'rm -rf "$TMPDIR"' EXIT

DAILY="$BACKUP_DIR/storage-$STAMP.tar.zst.age"
tar --numeric-owner -C "$SRC" -cf - . | zstd -T0 -3 -q -o "$TMP"
age -r "$(cat "$AGE_PUB")" -o "$DAILY" "$TMP"
sha256sum "$DAILY" > "$DAILY.sha256"
rm -rf "$TMPDIR"
trap - EXIT

# Cópias semanais (domingo) e mensais (dia 01), a partir do diário.
if [ "$(date +%u)" = "7" ]; then
  WEEKLY="$BACKUP_DIR/storage-weekly-$(date +%G-W%V).tar.zst.age"
  cp -f "$DAILY" "$WEEKLY"
  sha256sum "$WEEKLY" > "$WEEKLY.sha256"
fi
if [ "$(date +%d)" = "01" ]; then
  MONTHLY="$BACKUP_DIR/storage-monthly-$(date +%Y-%m).tar.zst.age"
  cp -f "$DAILY" "$MONTHLY"
  sha256sum "$MONTHLY" > "$MONTHLY.sha256"
fi

# Retenção por classe (diário 7d, semanal 28d, mensal 90d).
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-[0-9]*.tar.zst.age' -mtime +7 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-[0-9]*.tar.zst.age.sha256' -mtime +7 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-weekly-*.tar.zst.age' -mtime +28 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-weekly-*.tar.zst.age.sha256' -mtime +28 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-monthly-*.tar.zst.age' -mtime +90 -delete
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-monthly-*.tar.zst.age.sha256' -mtime +90 -delete

# Segurança: tar em claro de execução antiga (ou interrompida) não deve ficar.
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'storage-*.tar.zst' -mtime +1 -delete

echo "storage backup: $DAILY ($(du -h "$DAILY" | cut -f1))"
