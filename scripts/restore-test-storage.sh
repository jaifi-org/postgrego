#!/usr/bin/env bash
# Teste de restore do backup do volume postgrego_storage.
# Decifra o .age mais recente, lista o tar, extrai uma amostra e compara sha256.
#
# O tar em claro e os arquivos extraídos ficam em um diretório temporário
# privado (mktemp -d, 0700) removido pelo trap.
#
# Uso: restore-test-storage.sh [caminho/para/storage-*.tar.zst.age]
#
# Variáveis:
#   AGE_KEY   chave privada age   (padrão: ~/.secrets/age-postgrego.key)
#   BACKUPS   diretório de dumps  (padrão: <repo>/backups)
#   SRC       volume original     (padrão: volume Docker postgrego_storage)
#   SAMPLES   amostras comparadas (padrão: 5)
set -euo pipefail
umask 077

AGE_KEY="${AGE_KEY:-$HOME/.secrets/age-postgrego.key}"
BACKUPS="${BACKUPS:-$(cd "$(dirname "$0")/.." && pwd)/backups}"
SRC="${SRC:-/var/lib/docker/volumes/postgrego_storage/_data}"
SAMPLES="${SAMPLES:-5}"
DUMP="${1:-$(ls -t "$BACKUPS"/storage-[0-9]*.tar.zst.age 2>/dev/null | head -1)}"
[[ -f "$DUMP" ]] || { echo "backup não encontrado: $DUMP" >&2; exit 1; }
[[ -f "$AGE_KEY" ]] || { echo "chave age ausente: $AGE_KEY" >&2; exit 1; }

TMP="$(mktemp -d)"
TAR="$TMP/storage.tar"
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT

echo "== backup: $DUMP ($(du -h "$DUMP" | cut -f1))"

# 1) checksum do arquivo cifrado
EXPECTED="$(awk '{print $1}' "$DUMP.sha256")"
ACTUAL="$(sha256sum "$DUMP" | awk '{print $1}')"
if [[ "$EXPECTED" != "$ACTUAL" ]]; then
  echo "RESULTADO: FALHA (sha256 do .age não confere)" >&2
  exit 1
fi
echo "== sha256 do .age: OK"

# 2) decifra e descompacta
age -d -i "$AGE_KEY" "$DUMP" | zstd -d -q -o "$TAR"
FILES="$(tar -tf "$TAR" | grep -vc '/$')"
echo "== arquivos no tar: $FILES"
[[ "$FILES" -gt 0 ]] || { echo "RESULTADO: FALHA (tar vazio)" >&2; exit 1; }

# 3) amostra de arquivos regulares
tar -tf "$TAR" | grep -v '/$' | shuf -n "$SAMPLES" > "$TMP/sample.txt"
mkdir -p "$TMP/restore"
tar -xf "$TAR" -C "$TMP/restore" --files-from "$TMP/sample.txt"

OK=0
BAD=0
MISSING=0
while read -r p; do
  rel="${p#./}"
  src="$SRC/$rel"
  dst="$TMP/restore/$rel"
  if [[ ! -f "$src" ]]; then
    MISSING=$((MISSING+1))
    echo "  ausente na origem (ignorado): $rel"
    continue
  fi
  if [[ ! -f "$dst" ]]; then
    BAD=$((BAD+1))
    echo "  AUSENTE NO RESTORE: $rel"
    continue
  fi
  a="$(sha256sum "$src" | awk '{print $1}')"
  b="$(sha256sum "$dst" | awk '{print $1}')"
  if [[ "$a" == "$b" ]]; then
    OK=$((OK+1))
  else
    BAD=$((BAD+1))
    echo "  DIFERENTE: $rel"
  fi
done < "$TMP/sample.txt"

echo "== amostras: ok=$OK ruins=$BAD ausentes_origem=$MISSING"
if [[ "$BAD" -ne 0 || "$OK" -lt "$SAMPLES" ]]; then
  echo "RESULTADO: FALHA" >&2
  exit 1
fi
echo "RESULTADO: OK"
