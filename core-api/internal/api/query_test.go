package api

import (
	"net/url"
	"strings"
	"testing"
)

func defItem() TableDef { return testRegistry().Tables["items"] }

func TestQueryBuilderTenantAndDefaults(t *testing.T) {
	b, err := newQueryBuilder("public", "items", defItem(), map[string]string{"status": "text"}, "t1", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.whereSQL(), "tenant_id = $1") {
		t.Fatalf("where sem tenant: %s", b.whereSQL())
	}
	if b.limit != 1000 || b.offset != 0 {
		t.Fatalf("defaults inesperados: limit=%d offset=%d", b.limit, b.offset)
	}
	if !strings.Contains(b.selectSQL(), `"name"`) {
		t.Fatal("projeção default deveria conter name")
	}
}

func TestQueryBuilderProjectionAndOrder(t *testing.T) {
	q := url.Values{
		"select": {"id,name"},
		"order":  {"name.asc.nullslast", "created_at.desc"},
		"limit":  {"5"},
		"offset": {"10"},
	}
	b, err := newQueryBuilder("public", "items", defItem(), nil, "t1", q)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.selectSQL(); got != `"id", "name"` {
		t.Fatalf("projeção: %s", got)
	}
	sql := b.listSQL()
	for _, want := range []string{`order by "name" asc nulls last`, `"created_at" desc`, "limit 5 offset 10"} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL sem %q: %s", want, sql)
		}
	}
}

func TestQueryBuilderFilters(t *testing.T) {
	types := map[string]string{
		"id": "uuid", "name": "text", "email": "text", "status": "text",
		"created_at": "timestamptz", "updated_at": "timestamptz", "user_id": "uuid",
	}
	q := url.Values{
		"eq.name":   {"Ana"},
		"in.status": {"ativo,inativo"},
		"is.email":  {"notnull"},
		"gte.crea":  {"x"}, // coluna inexistente: deve falhar
	}
	if _, err := newQueryBuilder("public", "items", defItem(), types, "t1", q); err == nil {
		t.Fatal("aceitou coluna de filtro inexistente")
	}

	q.Del("gte.crea")
	q.Set("is.email", "notnull")
	b, err := newQueryBuilder("public", "items", defItem(), types, "t1", q)
	if err != nil {
		t.Fatal(err)
	}
	where := b.whereSQL()
	for _, want := range []string{`"name" = $2::text`, `= any($3::text[])`, `"email" is not null`} {
		if !strings.Contains(where, want) {
			t.Fatalf("where sem %q: %s", want, where)
		}
	}
	arr, ok := b.args[2].([]string)
	if !ok || len(arr) != 2 || arr[1] != "inativo" {
		t.Fatalf("in não separou valores: %#v", b.args[2])
	}
}

func TestQueryBuilderTypedFilters(t *testing.T) {
	def := TableDef{
		PK:         "id",
		Readable:   cols("id,created_at,amount,status"),
		Filterable: cols("id,created_at,amount,status"),
	}
	types := map[string]string{
		"id": "uuid", "created_at": "timestamptz", "amount": "numeric(12,2)", "status": "text",
	}
	q := url.Values{
		"eq.created_at": {"2026-01-01T00:00:00Z"},
		"gte.amount":    {"10"},
		"in.id":         {"a,b"},
		"neq.status":    {"x"},
	}
	b, err := newQueryBuilder("public", "items", def, types, "", q)
	if err != nil {
		t.Fatal(err)
	}
	where := b.whereSQL()
	for _, want := range []string{
		`"created_at" = $1::timestamptz`,
		`"amount" >= $2::numeric(12,2)`,
		`"id" = any($3::uuid[])`,
		`"status" <> $4::text`,
	} {
		if !strings.Contains(where, want) {
			t.Fatalf("where sem %q: %s", want, where)
		}
	}
	if strings.Contains(where, "::text =") || strings.Contains(where, "::text <>") {
		t.Fatalf("filtro ainda compara coluna como texto: %s", where)
	}
}

func TestQueryBuilderIsRequiresBoolean(t *testing.T) {
	def := TableDef{
		PK:         "id",
		Readable:   cols("id,status,active"),
		Filterable: cols("id,status,active"),
	}
	types := map[string]string{"id": "uuid", "status": "text", "active": "boolean"}

	b, err := newQueryBuilder("public", "items", def, types, "", url.Values{"is.active": {"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.whereSQL(), `"active" is true`) {
		t.Fatalf("is em booleano: %s", b.whereSQL())
	}
	if _, err := newQueryBuilder("public", "items", def, types, "", url.Values{"is.status": {"true"}}); err == nil {
		t.Fatal("aceitou is true em coluna text")
	}
	if _, err := newQueryBuilder("public", "items", def, types, "", url.Values{"is.status": {"null"}}); err != nil {
		t.Fatalf("is null deveria valer para qualquer tipo: %v", err)
	}
	if _, err := newQueryBuilder("public", "items", def, types, "", url.Values{"is.active": {"talvez"}}); err == nil {
		t.Fatal("aceitou is com valor inválido")
	}
	if _, err := newQueryBuilder("public", "items", def, types, "", url.Values{"or": {"status.is.true"}}); err == nil {
		t.Fatal("aceitou is true em coluna text no or")
	}
}

func TestQueryBuilderRejectsEmbeddedSelect(t *testing.T) {
	q := url.Values{"select": {"*,parent:items(name)"}}
	if _, err := newQueryBuilder("public", "orders", testRegistry().Tables["orders"], nil, "t1", q); err == nil {
		t.Fatal("aceitou relação embutida")
	}
}

func TestQueryBuilderOr(t *testing.T) {
	q := url.Values{"or": {"name.ilike.%25a%25,email.is.null"}}
	b, err := newQueryBuilder("public", "items", defItem(), nil, "t1", q)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.whereSQL(), " or ") || !strings.Contains(b.whereSQL(), `"email" is null`) {
		t.Fatalf("or mal formado: %s", b.whereSQL())
	}
}

func TestQueryBuilderOpenRead(t *testing.T) {
	def := TableDef{OpenRead: true, OpenWrite: true, PK: "id", HasUser: true,
		Filterable: cols("name"), Orderable: cols("created_at")}
	types := map[string]string{"id": "uuid", "name": "text", "created_at": "timestamptz"}
	b, err := newQueryBuilder("public", "tabela_nova", def, types, "t1", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	if got := b.selectSQL(); got != `"created_at", "id", "name"` {
		t.Fatalf("projeção OpenRead: %s", got)
	}
	if _, err := newQueryBuilder("public", "tabela_nova", def, types, "t1", url.Values{"select": {"name"}}); err != nil {
		t.Fatalf("coluna existente rejeitada: %v", err)
	}
	if _, err := newQueryBuilder("public", "tabela_nova", def, types, "t1", url.Values{"select": {"secret"}}); err == nil {
		t.Fatal("aceitou coluna inexistente")
	}
	if _, err := newQueryBuilder("public", "tabela_nova", def, types, "t1", url.Values{"eq.secret": {"x"}}); err == nil {
		t.Fatal("aceitou filtro fora da lista")
	}
}
