package api

import (
	"context"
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

// authMW revalida a sessão: ban, tenant inativo e perda de vínculo derrubam um
// access token ainda não expirado. Roda só com CORE_TEST_DSN.
func TestAuthMWRevalidatesSessionIntegration(t *testing.T) {
	dsn := os.Getenv("CORE_TEST_DSN")
	if dsn == "" {
		t.Skip("CORE_TEST_DSN não definido")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	database, err := dbpkg.Open(ctx, dsn, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	const tenant = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	const user = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	clean := func() {
		_, _ = database.Svc.Exec(ctx, `delete from core.refresh_tokens where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenant_members where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.users where id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenants where id = $1::uuid`, tenant)
	}
	clean()
	defer clean()

	for _, q := range []string{
		`insert into core.tenants (id, slug, name) values ('` + tenant + `', 'mw-teste', 'MW Test')`,
		`insert into core.users (id, email, name, email_verified)
		 values ('` + user + `', 'mw-teste@example.invalid', 'MW', true)`,
		`insert into core.tenant_members (tenant_id, user_id, role) values ('` + tenant + `', '` + user + `', 'member')`,
	} {
		if _, err := database.Svc.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	jwt := auth.NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	tok, _, err := jwt.Issue(user, tenant, "member")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		DB:      database,
		Auth:    auth.NewService(database, jwt),
		JWT:     jwt,
		Log:     slog.Default(),
		Service: []byte("service-key-de-teste"),
	}
	handler := srv.Routes()

	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := get(); rec.Code != http.StatusOK {
		t.Fatalf("sessão ativa: status = %d (%s)", rec.Code, rec.Body.String())
	}

	// Ban: o cache é invalidado como o adminPatchUser faria.
	if _, err := database.Svc.Exec(ctx, `update core.users set disabled_at = now() where id=$1::uuid`, user); err != nil {
		t.Fatal(err)
	}
	srv.InvalidateSession(user)
	rec := get()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("banido: status = %d", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"code":"account_disabled"`) {
		t.Fatalf("banido: código inesperado: %s", body)
	}

	// Reativação volta a funcionar.
	if _, err := database.Svc.Exec(ctx, `update core.users set disabled_at = null where id=$1::uuid`, user); err != nil {
		t.Fatal(err)
	}
	srv.InvalidateSession(user)
	if rec := get(); rec.Code != http.StatusOK {
		t.Fatalf("reativado: status = %d", rec.Code)
	}

	// Tenant inativo.
	if _, err := database.Svc.Exec(ctx, `update core.tenants set status = 'paused' where id=$1::uuid`, tenant); err != nil {
		t.Fatal(err)
	}
	srv.InvalidateSession(user)
	rec = get()
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"tenant_inactive"`) {
		t.Fatalf("tenant inativo: status = %d (%s)", rec.Code, rec.Body.String())
	}
	if _, err := database.Svc.Exec(ctx, `update core.tenants set status = 'active' where id=$1::uuid`, tenant); err != nil {
		t.Fatal(err)
	}

	// Vínculo removido: sessão inválida.
	if _, err := database.Svc.Exec(ctx,
		`delete from core.tenant_members where tenant_id=$1::uuid and user_id=$2::uuid`, tenant, user); err != nil {
		t.Fatal(err)
	}
	srv.InvalidateSession(user)
	rec = get()
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"invalid_token"`) {
		t.Fatalf("sem vínculo: status = %d (%s)", rec.Code, rec.Body.String())
	}

	// A service key continua passando sem revalidação de usuário.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	req.Header.Set("Authorization", "Bearer service-key-de-teste")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("service key: status = %d (%s)", rec.Code, rec.Body.String())
	}
}
