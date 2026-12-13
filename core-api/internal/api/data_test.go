package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/postgrego/postgrego/core-api/internal/auth"
	"github.com/postgrego/postgrego/core-api/internal/db"
)

func TestManifestTables(t *testing.T) {
	if _, ok := testRegistry().Tables["items"]; !ok {
		t.Fatal("items deveria estar exposta")
	}
	def := testRegistry().Tables["items"]
	if def.CanWrite("tenant_id") {
		t.Fatal("tenant_id não pode ser gravável")
	}
	if !def.CanFilter("name") || def.CanFilter("notes") {
		t.Fatal("filtros fora do esperado")
	}
}

func TestProtectedColumns(t *testing.T) {
	def := defItem()
	protected := []string{"id", "tenant_id", "user_id", "created_by", "updated_by", "created_at"}
	for _, c := range protected {
		if def.CanWrite(c) {
			t.Fatalf("PATCH/bulk não pode gravar %q", c)
		}
		if def.CanWriteCreate(c) {
			t.Fatalf("INSERT não pode gravar %q sem writable explícito", c)
		}
	}
	for _, c := range []string{"name", "email", "status", "notes"} {
		if !def.CanWrite(c) || !def.CanWriteCreate(c) {
			t.Fatalf("%q deveria ser gravável", c)
		}
	}
	narrow := TableDef{PK: "id", Writable: cols("name")}
	if !narrow.CanWriteCreate("name") || narrow.CanWriteCreate("email") || narrow.CanWrite("email") {
		t.Fatal("writable deveria continuar mandando nas colunas comuns")
	}
}

func TestProtectedColumnsOpenWrite(t *testing.T) {
	def := TableDef{PK: "id", OpenRead: true, OpenWrite: true}
	if !def.CanWrite("qualquer") || !def.CanWriteCreate("qualquer") {
		t.Fatal("open_write deveria liberar coluna comum")
	}
	for _, c := range []string{"tenant_id", "user_id", "created_by", "updated_by", "created_at"} {
		if def.CanWrite(c) {
			t.Fatalf("open_write não pode gravar %q", c)
		}
		if def.CanWriteCreate(c) {
			t.Fatalf("open_write não pode gravar %q no insert", c)
		}
	}
	if !def.CanWriteCreate("id") || def.CanWrite("id") {
		t.Fatal("open_write deve permitir a PK só no INSERT")
	}
	for _, c := range []string{"role", "updated_at"} {
		if !def.CanWrite(c) || !def.CanWriteCreate(c) {
			t.Fatalf("open_write deveria liberar a coluna de domínio %q", c)
		}
	}
}

func TestPKWritableOnlyOnCreate(t *testing.T) {
	def := TableDef{PK: "id", Writable: cols("id,name")}
	if def.CanWrite("id") {
		t.Fatal("PK não pode ser gravada em PATCH")
	}
	if !def.CanWriteCreate("id") {
		t.Fatal("PK explicitamente em writable pode vir no INSERT")
	}
	if !def.CanWriteCreate("name") {
		t.Fatal("name deveria ser gravável no INSERT")
	}
	open := TableDef{PK: "id", OpenWrite: true}
	if open.CanWrite("id") {
		t.Fatal("open_write não pode gravar a PK em PATCH")
	}
	if !open.CanWriteCreate("id") {
		t.Fatal("open_write deve permitir a PK no INSERT")
	}
	if !open.CanWriteCreate("updated_at") || !open.CanWrite("updated_at") {
		t.Fatal("open_write deve permitir updated_at")
	}
}

func TestUpsertClauseTenantGuard(t *testing.T) {
	row := map[string]any{
		"id":         "x",
		"tenant_id":  "t1",
		"user_id":    "u1",
		"name":       "novo",
		"status":     "ativo",
		"created_at": "agora",
		"updated_at": "agora",
	}
	got := upsertClause("items", true, []string{"id"}, row, false)
	want := `on conflict ("id") do update set "name" = excluded."name", "status" = excluded."status", "updated_at" = excluded."updated_at" ` +
		`where "items"."tenant_id" = excluded."tenant_id"`
	if got != want {
		t.Fatalf("upsert com tenant:\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, `"tenant_id" = excluded."tenant_id",`) || strings.Contains(got, `"user_id" =`) {
		t.Fatalf("coluna de identidade no SET: %s", got)
	}

	got = upsertClause("global_table", false, []string{"id"}, row, false)
	if strings.Contains(got, "where") {
		t.Fatalf("tabela sem tenant não leva guard: %s", got)
	}

	got = upsertClause("items", true, []string{"id"}, row, true)
	if got != `on conflict ("id") do nothing` {
		t.Fatalf("ignore_duplicates: %s", got)
	}

	onlyKeys := map[string]any{"id": "x", "tenant_id": "t1", "user_id": "u1", "created_at": "agora"}
	if got = upsertClause("items", true, []string{"id"}, onlyKeys, false); got != `on conflict ("id") do nothing` {
		t.Fatalf("SET vazio deveria virar do nothing: %s", got)
	}
}

func TestContentRange(t *testing.T) {
	cases := []struct {
		offset, limit int
		total         int64
		want          string
	}{
		{0, 1000, 0, "*/0"},
		{0, 1000, 3, "0-2/3"},
		{0, 2, 10, "0-1/10"},
		{8, 5, 10, "8-9/10"},
		{10, 5, 10, "*/10"},
		{1000, 50, 500, "*/500"},
		{0, 1000, 1, "0-0/1"},
	}
	for _, c := range cases {
		if got := contentRange(c.offset, c.limit, c.total); got != c.want {
			t.Fatalf("contentRange(%d,%d,%d) = %q, quer %q", c.offset, c.limit, c.total, got, c.want)
		}
	}
}

func TestPlaceholderFor(t *testing.T) {
	cases := []struct {
		typ string
		val any
		ph  string
	}{
		{"jsonb", map[string]any{"a": 1}, "$1::jsonb"},
		{"text[]", []any{"a", "b"}, "$1::text[]"},
		{"uuid", "abc", "$1"},
		{"boolean", true, "$1"},
	}
	for _, c := range cases {
		ph, _, err := placeholderFor(c.typ, c.val, 1)
		if err != nil {
			t.Fatalf("%s: %v", c.typ, err)
		}
		if ph != c.ph {
			t.Fatalf("%s: esperado %s, obtido %s", c.typ, c.ph, ph)
		}
	}
	if _, _, err := placeholderFor("text[]", "não-array", 1); err == nil {
		t.Fatal("deveria rejeitar array inválido")
	}
}

func TestPgArray(t *testing.T) {
	got := pgArray([]any{"a", nil, `x"y\z`})
	want := `{"a",NULL,"x\"y\\z"}`
	if got != want {
		t.Fatalf("esperado %s, obtido %s", want, got)
	}
}

// --- testes de handler (sem banco: param antes de qualquer query) ---

func testServer(defs map[string]TableDef) *Server {
	return &Server{
		Tables: defs,
		Log:    slog.New(slog.NewTextHandler(httptest.NewRecorder(), &slog.HandlerOptions{Level: slog.LevelError})),
	}
}

func withRole(r *http.Request, tenantID, role string) *http.Request {
	p := principal{claims: &auth.Claims{TenantID: tenantID, Role: role}}
	return r.WithContext(context.WithValue(r.Context(), principalKey, p))
}

func TestHandlerForbiddenRoleRead(t *testing.T) {
	defs := map[string]TableDef{
		"secret": {
			PK: "id", Readable: cols("id,name"), ReadRoles: []string{RoleOwner},
		},
	}
	s := testServer(defs)
	r := httptest.NewRequest("GET", "/api/data/secret", nil)
	r.SetPathValue("table", "secret")
	r = withRole(r, "t1", RoleMember)
	rec := httptest.NewRecorder()
	s.listData(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d, quer 403: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "forbidden_role") {
		t.Fatalf("corpo sem forbidden_role: %s", rec.Body.String())
	}
}

func TestHandlerForbiddenRoleWrite(t *testing.T) {
	defs := map[string]TableDef{
		"owned": {
			PK: "id", Readable: cols("id,name"), Writable: cols("name"),
			WriteRoles: []string{RoleOwner, RoleAdmin},
		},
	}
	s := testServer(defs)
	r := httptest.NewRequest("POST", "/api/data/owned", strings.NewReader(`{"name":"x"}`))
	r.SetPathValue("table", "owned")
	r = withRole(r, "t1", RoleMember)
	rec := httptest.NewRecorder()
	s.createData(rec, r)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "forbidden_role") {
		t.Fatalf("create: status=%d corpo=%s", rec.Code, rec.Body.String())
	}

	r = httptest.NewRequest("PATCH", "/api/data/owned/1", strings.NewReader(`{"name":"x"}`))
	r.SetPathValue("table", "owned")
	r.SetPathValue("id", "1")
	r = withRole(r, "t1", RoleMember)
	rec = httptest.NewRecorder()
	s.patchData(rec, r)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "forbidden_role") {
		t.Fatalf("patch: status=%d corpo=%s", rec.Code, rec.Body.String())
	}
}

func TestHandlerServiceBypassesRoles(t *testing.T) {
	def := TableDef{PK: "id", Readable: cols("id,name"), ReadRoles: []string{RoleOwner}}
	sc := dataScope{service: true, all: true}
	rec := httptest.NewRecorder()
	if !testServer(nil).scopeTable(rec, def, sc, false) {
		t.Fatalf("service key deveria ignorar read_roles: %s", rec.Body.String())
	}
}

func TestHandlerEmptyInsertBody(t *testing.T) {
	s := testServer(map[string]TableDef{
		"items": {PK: "id", Readable: cols("id,name"), Writable: cols("name")},
	})
	r := httptest.NewRequest("POST", "/api/data/items", strings.NewReader(`{}`))
	r.SetPathValue("table", "items")
	r = withRole(r, "t1", RoleOwner)
	rec := httptest.NewRecorder()
	s.createData(rec, r)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "empty_body") {
		t.Fatalf("status=%d corpo=%s", rec.Code, rec.Body.String())
	}
}

func TestScopeTableRoleMatrix(t *testing.T) {
	def := TableDef{
		PK: "id", Readable: cols("id"), ReadRoles: []string{RoleOwner, RoleAdmin},
		WriteRoles: []string{RoleOwner},
	}
	s := testServer(nil)
	user := func(role string) dataScope { return dataScope{tenant: db.Tenant{Role: role}} }

	if rec := httptest.NewRecorder(); !s.scopeTable(rec, def, user(RoleAdmin), false) {
		t.Fatalf("admin deveria ler: %s", rec.Body.String())
	}
	if rec := httptest.NewRecorder(); s.scopeTable(rec, def, user(RoleMember), false) {
		t.Fatal("member não deveria ler")
	}
	if rec := httptest.NewRecorder(); !s.scopeTable(rec, def, user(RoleOwner), true) {
		t.Fatalf("owner deveria gravar: %s", rec.Body.String())
	}
	if rec := httptest.NewRecorder(); s.scopeTable(rec, def, user(RoleAdmin), true) {
		t.Fatal("admin não deveria gravar")
	}
	if rec := httptest.NewRecorder(); s.scopeTable(rec, def, user(""), false) {
		t.Fatal("papel vazio não deveria ler tabela restrita")
	}
	open := TableDef{PK: "id", Readable: cols("id")}
	if rec := httptest.NewRecorder(); !s.scopeTable(rec, open, user(RoleMember), true) {
		t.Fatal("sem read_roles/write_roles qualquer papel do tenant passa")
	}
}
