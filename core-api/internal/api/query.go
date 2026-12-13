package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
)

// Filtros suportados pelo Auto-CRUD. É um subconjunto deliberadamente pequeno
// do PostgREST: nada de SQL livre, nada de relações arbitrárias. Toda coluna
// passa pela allowlist da tabela (TableDef.Filterable).
var allowedOps = map[string]bool{
	"eq": true, "neq": true, "gt": true, "gte": true, "lt": true, "lte": true,
	"like": true, "ilike": true, "in": true, "is": true, "contains": true,
}

type queryBuilder struct {
	schema     string
	table      string
	def        TableDef
	types      map[string]string
	selectCols []string
	where      []string
	args       []any
	order      []string
	limit      int
	offset     int
	count      bool
	// tenantFiltered indica que where[0] é o filtro de tenant injetado.
	tenantFiltered bool
}

func qualify(schema, name string) string {
	if schema == "" {
		schema = "public"
	}
	return pgx.Identifier{schema}.Sanitize() + "." + pgx.Identifier{name}.Sanitize()
}

func newQueryBuilder(schema, table string, def TableDef, types map[string]string, tenantID string, q url.Values) (*queryBuilder, error) {
	b := &queryBuilder{schema: schema, table: table, def: def, types: types, limit: 1000}
	// Defesa em profundidade: além da RLS, toda query de usuário já nasce
	// filtrada pelo tenant do token. Chamadas de serviço com "*" não têm tenant.
	if tenantID != "" {
		b.where = append(b.where, "tenant_id = "+b.arg(tenantID))
		b.tenantFiltered = true
	}
	if err := b.parseSelect(q.Get("select")); err != nil {
		return nil, err
	}
	if err := b.parseLimitOffset(q); err != nil {
		return nil, err
	}
	if err := b.parseOrder(q["order"]); err != nil {
		return nil, err
	}
	if err := b.parseFilters(q); err != nil {
		return nil, err
	}
	b.count = q.Get("count") == "exact"
	return b, nil
}

func (b *queryBuilder) arg(v any) string {
	b.args = append(b.args, v)
	return fmt.Sprintf("$%d", len(b.args))
}

func (b *queryBuilder) parseSelect(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "*" {
		b.selectCols = readableCols(b.def, b.types)
		return nil
	}
	if strings.Contains(raw, "(") || strings.Contains(raw, ":") {
		return fmt.Errorf("select com relação embutida não é suportado; use os endpoints explícitos")
	}
	var out []string
	for _, c := range strings.Split(raw, ",") {
		c = strings.TrimSpace(strings.SplitN(c, "::", 2)[0])
		if c == "" {
			continue
		}
		if !b.def.CanRead(c) {
			return fmt.Errorf("coluna não legível: %s", c)
		}
		if b.def.OpenRead && b.types[c] == "" {
			return fmt.Errorf("coluna inexistente: %s", c)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		b.selectCols = readableCols(b.def, b.types)
		return nil
	}
	b.selectCols = out
	return nil
}

func (b *queryBuilder) parseLimitOffset(q url.Values) error {
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			return fmt.Errorf("limit inválido (1..1000)")
		}
		b.limit = n
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("offset inválido")
		}
		b.offset = n
	}
	return nil
}

func (b *queryBuilder) parseOrder(vals []string) error {
	for _, raw := range vals {
		for _, item := range strings.Split(raw, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			parts := strings.Split(item, ".")
			col := parts[0]
			if !b.def.CanOrder(col) {
				return fmt.Errorf("ordenação não permitida: %s", col)
			}
			dir := "asc"
			nulls := ""
			for _, p := range parts[1:] {
				switch strings.ToLower(p) {
				case "asc", "desc":
					dir = strings.ToLower(p)
				case "nullsfirst":
					nulls = " nulls first"
				case "nullslast":
					nulls = " nulls last"
				case "": // parte vazia
				default:
					return fmt.Errorf("ordenação inválida: %s", item)
				}
			}
			b.order = append(b.order, ident(col)+" "+dir+nulls)
		}
	}
	return nil
}

func (b *queryBuilder) parseFilters(q url.Values) error {
	keys := make([]string, 0, len(q))
	for key := range q {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		vals := q[key]
		switch key {
		case "select", "order", "limit", "offset", "count", "or",
			"head", "all", "ignore_duplicates", "on_conflict":
			continue
		}
		op, col, ok := strings.Cut(key, ".")
		if !ok || !allowedOps[op] {
			return fmt.Errorf("filtro não suportado: %s", key)
		}
		if !b.def.CanFilter(col) {
			return fmt.Errorf("filtro não permitido: %s", col)
		}
		if err := b.addCondition(op, col, vals); err != nil {
			return err
		}
	}
	// OR simples: "col.op.valor,col.op.valor" (o que o app usa hoje).
	if raw := q.Get("or"); raw != "" {
		cond, err := b.orGroup(raw)
		if err != nil {
			return err
		}
		b.where = append(b.where, cond)
	}
	return nil
}

func (b *queryBuilder) addCondition(op, col string, vals []string) error {
	if len(vals) == 0 {
		return fmt.Errorf("filtro %s.%s sem valor", col, op)
	}
	id := ident(col)
	switch op {
	case "eq":
		b.where = append(b.where, fmt.Sprintf("%s = %s", id, b.typedArg(col, vals[0])))
	case "neq":
		b.where = append(b.where, fmt.Sprintf("%s <> %s", id, b.typedArg(col, vals[0])))
	case "gt", "gte", "lt", "lte":
		sym := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[op]
		b.where = append(b.where, fmt.Sprintf("%s %s %s", id, sym, b.typedArg(col, vals[0])))
	case "like", "ilike":
		b.where = append(b.where, fmt.Sprintf("%s::text %s %s", id, strings.ToUpper(op), b.arg(vals[0])))
	case "in":
		items := vals
		if len(items) == 1 && strings.Contains(items[0], ",") {
			items = strings.Split(items[0], ",")
		}
		if typ := b.colType(col); typ != "" && !strings.HasSuffix(typ, "[]") {
			// Compara já no tipo da coluna: preserva índice e semântica
			// (timestamps, numéricos) em vez de col::text.
			b.where = append(b.where, fmt.Sprintf("%s = any(%s::%s[])", id, b.arg(items), typ))
		} else {
			b.where = append(b.where, fmt.Sprintf("%s::text = any(%s::text[])", id, b.arg(items)))
		}
	case "is":
		val := strings.ToLower(strings.TrimSpace(vals[0]))
		switch val {
		case "null":
			b.where = append(b.where, id+" is null")
		case "notnull":
			b.where = append(b.where, id+" is not null")
		case "true", "false":
			if typ := b.colType(col); typ != "" && typ != "boolean" && typ != "bool" {
				return fmt.Errorf("is %s exige coluna booleana (%s é %s)", val, col, typ)
			}
			b.where = append(b.where, id+" is "+val)
		default:
			return fmt.Errorf("is inválido: %s", vals[0])
		}
	case "contains":
		typ := b.types[col]
		switch {
		case typ == "jsonb" || typ == "json":
			b.where = append(b.where, fmt.Sprintf("%s @> %s::jsonb", id, b.arg(vals[0])))
		case strings.HasSuffix(typ, "[]"):
			var arr []any
			if err := json.Unmarshal([]byte(vals[0]), &arr); err != nil {
				return fmt.Errorf("contains espera um array JSON")
			}
			b.where = append(b.where, fmt.Sprintf("%s @> %s::%s", id, b.arg(pgArray(arr)), typ))
		default:
			return fmt.Errorf("contains não suportado para o tipo %s", typ)
		}
	}
	return nil
}

// castRE aceita os formatos devolvidos por format_type (ex.: "text",
// "timestamp(3) with time zone", "numeric(10,2)", "text[]"). Qualquer coisa
// fora disso (nome qualificado, aspas) cai para o placeholder sem cast.
var castRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_ ,()\[\]]*$`)

// colType devolve o tipo da coluna quando ele é seguro para interpolar no SQL.
func (b *queryBuilder) colType(col string) string {
	typ := b.types[col]
	if typ == "" || !castRE.MatchString(typ) {
		return ""
	}
	return typ
}

// typedArg registra o argumento e o devolve com cast para o tipo da coluna,
// para que eq/neq/gt/gte/lt/lte comparem no tipo real (índice e precisão).
func (b *queryBuilder) typedArg(col string, v any) string {
	ph := b.arg(v)
	if typ := b.colType(col); typ != "" {
		return ph + "::" + typ
	}
	return ph
}

// orGroup monta "(cond1 or cond2 ...)" com as mesmas validações por coluna.
func (b *queryBuilder) orGroup(raw string) (string, error) {
	var parts []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		seg := strings.SplitN(item, ".", 3)
		if len(seg) != 3 {
			return "", fmt.Errorf("condição or inválida: %s", item)
		}
		col, op, val := seg[0], seg[1], seg[2]
		if !allowedOps[op] || op == "in" || op == "contains" {
			return "", fmt.Errorf("operador or não suportado: %s", op)
		}
		if !b.def.CanFilter(col) {
			return "", fmt.Errorf("filtro não permitido: %s", col)
		}
		id := ident(col)
		switch op {
		case "eq":
			parts = append(parts, fmt.Sprintf("%s = %s", id, b.typedArg(col, val)))
		case "neq":
			parts = append(parts, fmt.Sprintf("%s <> %s", id, b.typedArg(col, val)))
		case "gt", "gte", "lt", "lte":
			sym := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[op]
			parts = append(parts, fmt.Sprintf("%s %s %s", id, sym, b.typedArg(col, val)))
		case "like", "ilike":
			parts = append(parts, fmt.Sprintf("%s::text %s %s", id, strings.ToUpper(op), b.arg(val)))
		case "is":
			v := strings.ToLower(strings.TrimSpace(val))
			switch v {
			case "null":
				parts = append(parts, id+" is null")
			case "notnull":
				parts = append(parts, id+" is not null")
			case "true", "false":
				if typ := b.colType(col); typ != "" && typ != "boolean" && typ != "bool" {
					return "", fmt.Errorf("is %s exige coluna booleana (%s é %s)", v, col, typ)
				}
				parts = append(parts, id+" is "+v)
			default:
				return "", fmt.Errorf("is inválido: %s", val)
			}
		}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("or vazio")
	}
	return "(" + strings.Join(parts, " or ") + ")", nil
}

// noUserFilter informa se não há filtro além do tenant injetado.
func (b *queryBuilder) noUserFilter() bool {
	if b.tenantFiltered {
		return len(b.where) <= 1
	}
	return len(b.where) == 0
}

// readableCols devolve as colunas de leitura: lista explícita ou, para
// OpenRead, todo o catálogo da tabela em ordem determinística.
func readableCols(def TableDef, types map[string]string) []string {
	if len(def.Readable) > 0 {
		return append([]string(nil), def.Readable...)
	}
	out := make([]string, 0, len(types))
	for c := range types {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func (b *queryBuilder) whereSQL() string {
	if len(b.where) == 0 {
		return "true"
	}
	return strings.Join(b.where, " and ")
}

func (b *queryBuilder) selectSQL() string {
	out := make([]string, 0, len(b.selectCols))
	for _, c := range b.selectCols {
		out = append(out, ident(c))
	}
	return strings.Join(out, ", ")
}

func (b *queryBuilder) listSQL() string {
	sql := fmt.Sprintf("select %s from %s where %s",
		b.selectSQL(), qualify(b.schema, b.table), b.whereSQL())
	if len(b.order) > 0 {
		sql += " order by " + strings.Join(b.order, ", ")
	}
	return sql + fmt.Sprintf(" limit %d offset %d", b.limit, b.offset)
}

func (b *queryBuilder) countSQL() string {
	return fmt.Sprintf("select count(*) from %s where %s", qualify(b.schema, b.table), b.whereSQL())
}

// writeQueryError traduz erro de validação do builder em 400.
func writeQueryError(w http.ResponseWriter, err error) {
	httpx.Error(w, http.StatusBadRequest, "bad_query", err.Error())
}
