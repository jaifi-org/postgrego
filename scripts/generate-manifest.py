#!/usr/bin/env python3
"""
Gera o manifesto de dados de UM projeto para o core-api.

O core-api é genérico: ele não conhece nomes de tabelas de produto. Este script
lê o catálogo do Postgrego (colunas/PK) e, opcionalmente, um inventário de uso
do app (filtros/ordenação) e grava um JSON no formato aceito por
CORE_API_MANIFEST.

O manifesto gerado é FECHADO por padrão: `readable`/`writable` saem como listas
explícitas do catálogo (colunas de credencial ficam de fora) e os papéis do
tenant são restringidos por `read_roles`/`write_roles`. As opções
--open-read/--open-write existem só para compatibilidade com manifestos
antigos: elas liberam TODAS as colunas e emitem um aviso.

Uso:
  ./scripts/generate-manifest.py --name crm --schema public --out manifests/crm.json
  ./scripts/generate-manifest.py --inventory docs/inventario.json \
      --public-bucket branding --public-bucket wa-ad-creatives

O manifesto gerado é do PRODUTO, não do Postgrego: mantenha-o fora do repo do
template (manifests/*.json é ignorado, exceto example.json).
"""
import argparse
import json
import os
import pathlib
import subprocess
import sys

# Container do Postgres; acompanha o prefixo do projeto (POSTGREGO_PROJECT).
DB = os.environ.get("POSTGREGO_PROJECT", "postgrego") + "-postgres"
DB_USER = "postgres"
SKIP = {"goose_db_version"}

# Fragmentos de nome que indicam credencial/segredo. Ficam fora de
# readable/writable por padrão; o operador precisa liberar manualmente.
SENSITIVE_HINTS = ("token", "secret", "password", "key", "session", "credential")

# Colunas que o core-api nunca grava a partir do cliente (identidade, tenant,
# autoria e ciclo de vida). O servidor injeta tenant_id/user_id e o banco cuida
# de created_at/updated_at, então elas não entram em `writable`.
PROTECTED_COLUMNS = {
    "id", "tenant_id", "user_id", "created_by", "updated_by",
    "role", "created_at", "updated_at",
}

VALID_ROLES = ("owner", "admin", "member")


def psql(sql: str, container: str = DB) -> str:
    p = subprocess.run(
        ["docker", "exec", "-i", container, "psql", "-U", DB_USER, "-d", "postgres", "-tA", "-F", "|", "-c", sql],
        capture_output=True,
        text=True,
    )
    if p.returncode != 0:
        raise SystemExit(p.stderr.strip())
    return p.stdout.strip()


def is_sensitive(column: str) -> bool:
    name = column.lower()
    return any(hint in name for hint in SENSITIVE_HINTS)


def role_list(value: str) -> list[str]:
    out = [r.strip().lower() for r in value.split(",") if r.strip()]
    invalid = [r for r in out if r not in VALID_ROLES]
    if invalid:
        raise argparse.ArgumentTypeError(
            f"papel inválido: {','.join(invalid)} (use owner, admin ou member)"
        )
    return out


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--name", required=True)
    ap.add_argument(
        "--schema",
        default="public",
        help="schema do produto a inventariar (default: public)",
    )
    ap.add_argument(
        "--container",
        default=DB,
        help=f"container do Postgres (default: {DB})",
    )
    ap.add_argument("--inventory", default="")
    ap.add_argument("--public-bucket", action="append", default=[])
    ap.add_argument("--out", default="")
    ap.add_argument(
        "--read-roles",
        type=role_list,
        default=role_list("owner,admin,member"),
        help="papéis do tenant que podem ler (default: owner,admin,member)",
    )
    ap.add_argument(
        "--write-roles",
        type=role_list,
        default=role_list("owner,admin"),
        help="papéis do tenant que podem gravar (default: owner,admin)",
    )
    ap.add_argument(
        "--open-read",
        action="store_true",
        help="compatibilidade: open_read=true (expõe todas as colunas; evite)",
    )
    ap.add_argument(
        "--open-write",
        action="store_true",
        help="compatibilidade: open_write=true (grava todas as colunas; evite)",
    )
    args = ap.parse_args()

    if args.open_read:
        print(
            "aviso: --open-read libera a leitura de TODAS as colunas da tabela, "
            "inclusive credenciais; prefira readable/writable.",
            file=sys.stderr,
        )
    if args.open_write:
        print(
            "aviso: --open-write libera a escrita de TODAS as colunas da tabela "
            "(exceto id/tenant_id/user_id/created_at/updated_at); prefira readable/writable.",
            file=sys.stderr,
        )

    inv = {}
    if args.inventory:
        inv = json.loads(pathlib.Path(args.inventory).read_text()).get("tables", {})

    rows = psql(f"""
        select c.relname,
               (select count(*) from information_schema.columns ic
                 where ic.table_schema=c.relnamespace::regnamespace::text
                   and ic.table_name=c.relname and ic.column_name='tenant_id'),
               (select count(*) from information_schema.columns ic
                 where ic.table_schema=c.relnamespace::regnamespace::text
                   and ic.table_name=c.relname and ic.column_name='user_id'),
               coalesce((select string_agg(a.attname, ',' order by k.ord)
                   from pg_constraint con
                   join unnest(con.conkey) with ordinality k(attnum, ord) on true
                   join pg_attribute a on a.attrelid=con.conrelid and a.attnum=k.attnum
                  where con.conrelid=c.oid and con.contype='p'), ''),
               coalesce((select string_agg(column_name, ',' order by ordinal_position)
                   from information_schema.columns ic
                  where ic.table_schema=c.relnamespace::regnamespace::text
                    and ic.table_name=c.relname), '')
          from pg_class c
         where c.relnamespace = '{args.schema}'::regnamespace and c.relkind='r'
    """, args.container)

    tables = {}
    for line in rows.splitlines():
        name, ten, usr, pk, cols = line.split("|")
        if name in SKIP or not pk:
            continue
        colset = set(c for c in cols.split(",") if c)
        all_cols = [c for c in cols.split(",") if c]
        composite = "," in pk
        pk_col = pk.split(",")[0]
        used = inv.get(name, {})

        sensitive = [c for c in all_cols if is_sensitive(c)]
        readable = [c for c in all_cols if not is_sensitive(c)]
        writable = [
            c for c in readable
            if c not in PROTECTED_COLUMNS
        ]
        if sensitive:
            print(
                f"aviso: {args.schema}.{name}: colunas sensíveis fora de "
                f"readable/writable: {','.join(sensitive)}",
                file=sys.stderr,
            )
            if args.open_read or args.open_write:
                print(
                    f"aviso: {args.schema}.{name}: --open-* ainda expõe essas colunas; "
                    "remova o opt-in ou proteja via RLS/views.",
                    file=sys.stderr,
                )

        # Filtrar por qualquer coluna existente espelha o comportamento do
        # PostgREST legado; a RLS continua sendo a fronteira de tenant.
        flt = sorted(colset)
        order = [c for c in used.get("order", []) if c in colset]
        for c in ("created_at", "updated_at"):
            if c in colset and c not in order:
                order.append(c)

        entry = {"pk": pk_col}
        if args.open_read:
            entry["open_read"] = True
        else:
            entry["readable"] = readable or [pk_col]
        if args.open_write:
            entry["open_write"] = True
        else:
            entry["writable"] = writable
        entry["has_user"] = usr == "1"
        entry["filterable"] = flt or [pk_col]
        entry["orderable"] = order or [pk_col]
        entry["read_roles"] = args.read_roles
        entry["write_roles"] = args.write_roles
        if composite:
            entry["no_single"] = True
        if ten != "1":
            entry["service_only"] = True
        tables[name] = entry

    buckets = {}
    if args.public_bucket:
        try:
            existing = psql(
                "select distinct bucket from core.files order by 1",
                args.container,
            ).splitlines()
        except SystemExit:
            existing = []
        for b in sorted(set(existing) | set(args.public_bucket)):
            buckets[b] = {"public": b in args.public_bucket}

    manifest = {"name": args.name, "schema": args.schema, "tables": tables}
    if buckets:
        manifest["buckets"] = buckets
    out = json.dumps(manifest, indent=2, ensure_ascii=False) + "\n"
    if args.out:
        pathlib.Path(args.out).parent.mkdir(parents=True, exist_ok=True)
        pathlib.Path(args.out).write_text(out)
        print(f"{args.out}: {len(tables)} tabelas, {len(buckets)} buckets")
    else:
        print(out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
