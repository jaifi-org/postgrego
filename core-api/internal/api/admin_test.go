package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/postgrego/postgrego/core-api/internal/auth"
	dbpkg "github.com/postgrego/postgrego/core-api/internal/db"
)

// adminUsersQuery é o ponto único do SQL de listagem: o filtro de tenant e a
// contagem precisam sair daqui, sem duplicação entre os handlers.
func TestAdminUsersQueryTenantFilter(t *testing.T) {
	list, count := adminUsersQuery("")
	if strings.Contains(list, "tenant_members") || strings.Contains(count, "tenant_members") {
		t.Fatalf("listagem global não deve filtrar por tenant:\nlist=%s\ncount=%s", list, count)
	}
	for _, want := range []string{"from core.users u", "order by u.created_at desc", "limit $1 offset $2"} {
		if !strings.Contains(list, want) {
			t.Errorf("listagem global sem %q:\n%s", want, list)
		}
	}
	if !strings.Contains(count, "select count(*) from core.users") {
		t.Errorf("contagem global inesperada:\n%s", count)
	}

	const tenant = "11111111-1111-1111-1111-111111111111"
	list, count = adminUsersQuery(tenant)
	for name, q := range map[string]string{"listagem": list, "contagem": count} {
		for _, want := range []string{
			"join core.tenant_members m",
			"m.user_id = u.id",
			"m.tenant_id = $1",
		} {
			if !strings.Contains(q, want) {
				t.Errorf("%s filtrada sem %q:\n%s", name, want, q)
			}
		}
	}
	if !strings.Contains(list, "m.role::text") {
		t.Errorf("listagem por tenant deve trazer o papel:\n%s", list)
	}
	if !strings.Contains(list, "limit $2 offset $3") {
		t.Errorf("paginação por tenant deve usar $2/$3:\n%s", list)
	}
	if strings.Contains(count, "limit") || strings.Contains(count, "offset") {
		t.Errorf("contagem não deve paginar:\n%s", count)
	}
}

func TestIsUUID(t *testing.T) {
	valid := []string{
		"11111111-1111-1111-1111-111111111111",
		"AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
		"00000000-0000-0000-0000-000000000000",
	}
	for _, v := range valid {
		if !isUUID(v) {
			t.Errorf("isUUID(%q) = false", v)
		}
	}
	invalid := []string{
		"",
		"nao-e-uuid",
		"11111111-1111-1111-1111-11111111111",   // curto
		"11111111-1111-1111-1111-1111111111111", // longo
		"111111111111111111111111111111111111",  // sem hífens
		"11111111-1111-1111-1111-11111111111g",
		"1111111x-1111-1111-1111-111111111111",
	}
	for _, v := range invalid {
		if isUUID(v) {
			t.Errorf("isUUID(%q) = true", v)
		}
	}
}

// tenant_id inválido é rejeitado antes de qualquer consulta, e /admin/* nunca
// aceita JWT de usuário (só service key).
func TestAdminRejectsInvalidTenantIDAndUserJWT(t *testing.T) {
	jwt := auth.NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	srv := &Server{
		JWT:     jwt,
		Service: []byte("service-key-de-teste"),
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	handler := srv.Routes()

	call := func(path, token string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(rec, req)
		return rec
	}

	for _, path := range []string{
		"/admin/users?tenant_id=nao-e-uuid",
		"/admin/tenants/nao-e-uuid/users",
	} {
		rec := call(path, "service-key-de-teste")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, esperado 400 (%s)", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "tenant_id inválido") {
			t.Errorf("%s: corpo inesperado: %s", path, rec.Body.String())
		}
	}

	// JWT de usuário válido continua barrado pelo serviceMW.
	tok, _, err := jwt.Issue("22222222-2222-2222-2222-222222222222",
		"33333333-3333-3333-3333-333333333333", "owner")
	if err != nil {
		t.Fatal(err)
	}
	rec := call("/admin/users", tok)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("JWT de usuário em /admin: status = %d, esperado 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "requer service key") {
		t.Fatalf("JWT de usuário em /admin: corpo inesperado: %s", rec.Body.String())
	}
}

// TestAdminTenantUsersIntegration roda com um Postgres real (CORE_TEST_DSN).
func TestAdminTenantUsersIntegration(t *testing.T) {
	dsn := os.Getenv("CORE_TEST_DSN")
	if dsn == "" {
		t.Skip("CORE_TEST_DSN não definido")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	database, err := dbpkg.Open(ctx, dsn, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	const (
		tenantA = "a1111111-1111-1111-1111-111111111111"
		tenantB = "b2222222-2222-2222-2222-222222222222"
		userA   = "a3333333-3333-3333-3333-333333333333"
		userB   = "b4444444-4444-4444-4444-444444444444"
	)
	clean := func() {
		_, _ = database.Svc.Exec(ctx,
			`delete from core.audit_logs where tenant_id in ($1::uuid,$2::uuid)`, tenantA, tenantB)
		_, _ = database.Svc.Exec(ctx,
			`delete from core.refresh_tokens where user_id in ($1::uuid,$2::uuid)`, userA, userB)
		_, _ = database.Svc.Exec(ctx,
			`delete from core.tenant_members where tenant_id in ($1::uuid,$2::uuid)`, tenantA, tenantB)
		_, _ = database.Svc.Exec(ctx,
			`delete from core.users where email like 'admin-teste-%@example.invalid'`)
		_, _ = database.Svc.Exec(ctx,
			`delete from core.users where id in ($1::uuid,$2::uuid)`, userA, userB)
		_, _ = database.Svc.Exec(ctx,
			`delete from core.tenants where id in ($1::uuid,$2::uuid)`, tenantA, tenantB)
	}
	clean()
	defer clean()

	for _, step := range []struct {
		query string
		args  []any
	}{
		{`insert into core.tenants (id, slug, name) values ($1::uuid,'admin-teste-a','Admin Teste A')`, []any{tenantA}},
		{`insert into core.tenants (id, slug, name) values ($1::uuid,'admin-teste-b','Admin Teste B')`, []any{tenantB}},
		{`insert into core.users (id, email, name, email_verified)
		  values ($1::uuid,'admin-teste-a@example.invalid','Teste A',true)`, []any{userA}},
		{`insert into core.users (id, email, name, email_verified)
		  values ($1::uuid,'admin-teste-b@example.invalid','Teste B',true)`, []any{userB}},
		{`insert into core.tenant_members (tenant_id, user_id, role)
		  values ($1::uuid,$2::uuid,'admin')`, []any{tenantA, userA}},
		{`insert into core.tenant_members (tenant_id, user_id, role)
		  values ($1::uuid,$2::uuid,'owner')`, []any{tenantB, userB}},
	} {
		if _, err := database.Svc.Exec(ctx, step.query, step.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	jwt := auth.NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	srv := &Server{
		DB:      database,
		JWT:     jwt,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Service: []byte("service-key-de-teste"),
	}
	handler := srv.Routes()

	call := func(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer service-key-de-teste")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	type tenantList struct {
		Users []struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"users"`
		Total int64 `json:"total"`
	}
	decodeList := func(rec *httptest.ResponseRecorder) tenantList {
		t.Helper()
		var out tenantList
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("JSON inválido: %v (%s)", err, rec.Body.String())
		}
		return out
	}

	rec := call(http.MethodGet, "/admin/tenants/"+tenantA+"/users", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("listar tenant: status = %d (%s)", rec.Code, rec.Body.String())
	}
	list := decodeList(rec)
	if list.Total != 1 || len(list.Users) != 1 {
		t.Fatalf("listar tenant: total=%d users=%d (%s)", list.Total, len(list.Users), rec.Body.String())
	}
	if list.Users[0].ID != userA || list.Users[0].Role != "admin" {
		t.Fatalf("listar tenant: usuário/papel inesperado: %+v", list.Users[0])
	}

	rec = call(http.MethodGet, "/admin/users?tenant_id="+tenantA, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("listar global filtrado: status = %d (%s)", rec.Code, rec.Body.String())
	}
	list = decodeList(rec)
	if list.Total != 1 || len(list.Users) != 1 {
		t.Fatalf("filtro por tenant: total=%d users=%d (%s)", list.Total, len(list.Users), rec.Body.String())
	}

	// A listagem global mantém o shape antigo (sem "role").
	rec = call(http.MethodGet, "/admin/users", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("listar global: status = %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"role"`) {
		t.Fatalf("listagem global ganhou campo role: %s", rec.Body.String())
	}

	// Criação via admin, com ator em X-User-ID e tenant explícito.
	rec = call(http.MethodPost, "/admin/users",
		`{"email":"admin-teste-novo@example.invalid","password":"senha-de-teste","name":"Novo","tenant_id":"`+tenantA+`","role":"member"}`,
		map[string]string{"X-User-ID": userA})
	if rec.Code != http.StatusCreated {
		t.Fatalf("criar usuário: status = %d (%s)", rec.Code, rec.Body.String())
	}
	var created struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.User.ID == "" {
		t.Fatalf("criar usuário: resposta inválida: %v (%s)", err, rec.Body.String())
	}

	var auditUser, auditAction string
	var auditTenant string
	if err := database.Svc.QueryRow(ctx, `
		select user_id::text, action, tenant_id::text
		  from core.audit_logs
		 where entity = 'user' and entity_id = $1 and action = 'admin.user.create'`,
		created.User.ID).Scan(&auditUser, &auditAction, &auditTenant); err != nil {
		t.Fatalf("auditoria de criação ausente: %v", err)
	}
	if auditUser != userA || auditTenant != tenantA || auditAction != "admin.user.create" {
		t.Fatalf("auditoria de criação inesperada: user=%q tenant=%q action=%q",
			auditUser, auditTenant, auditAction)
	}

	// Patch (desbanir) também audita, resolvendo o tenant pelo vínculo.
	rec = call(http.MethodPatch, "/admin/users/"+created.User.ID, `{"ban_duration":"none"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch usuário: status = %d (%s)", rec.Code, rec.Body.String())
	}
	var patchTenant, banned string
	if err := database.Svc.QueryRow(ctx, `
		select tenant_id::text, metadata->>'banned'
		  from core.audit_logs
		 where entity = 'user' and entity_id = $1 and action = 'admin.user.update'`,
		created.User.ID).Scan(&patchTenant, &banned); err != nil {
		t.Fatalf("auditoria de patch ausente: %v", err)
	}
	if patchTenant != tenantA || banned != "false" {
		t.Fatalf("auditoria de patch inesperada: tenant=%q banned=%q", patchTenant, banned)
	}

	// Exclusão audita com o tenant resolvido antes do CASCADE.
	rec = call(http.MethodDelete, "/admin/users/"+created.User.ID, "", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("excluir usuário: status = %d (%s)", rec.Code, rec.Body.String())
	}
	var deleteTenant string
	if err := database.Svc.QueryRow(ctx, `
		select tenant_id::text
		  from core.audit_logs
		 where entity = 'user' and entity_id = $1 and action = 'admin.user.delete'`,
		created.User.ID).Scan(&deleteTenant); err != nil {
		t.Fatalf("auditoria de exclusão ausente: %v", err)
	}
	if deleteTenant != tenantA {
		t.Fatalf("auditoria de exclusão: tenant=%q", deleteTenant)
	}

	rec = call(http.MethodGet, "/admin/tenants/"+tenantA+"/users", "", nil)
	if list := decodeList(rec); list.Total != 1 {
		t.Fatalf("após exclusão: total=%d (%s)", list.Total, rec.Body.String())
	}
}
