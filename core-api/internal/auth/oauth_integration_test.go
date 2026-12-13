package auth

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	dbpkg "github.com/postgrego/postgrego/core-api/internal/db"
)

// Integração do login social contra o schema real. Roda só com CORE_TEST_DSN.
func TestLoginOAuthIntegration(t *testing.T) {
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

	const tenant = "55555555-5555-5555-5555-555555555555"
	const user = "66666666-6666-6666-6666-666666666666"
	const email = "oauth-test@example.invalid"
	clean := func() {
		_, _ = database.Svc.Exec(ctx, `delete from core.refresh_tokens where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.user_identities where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenant_members where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.users where id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenants where id = $1::uuid`, tenant)
	}
	clean()
	defer clean()

	if _, err := database.Svc.Exec(ctx, `
		insert into core.tenants (id, slug, name) values ($1::uuid, 'oauth-test', 'OAuth Test')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Svc.Exec(ctx, `
		insert into core.users (id, email, name, email_verified)
		values ($1::uuid, $2, '', false)`, user, email); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Svc.Exec(ctx, `
		insert into core.tenant_members (tenant_id, user_id, role)
		values ($1::uuid, $2::uuid, 'owner')`, tenant, user); err != nil {
		t.Fatal(err)
	}

	jwt := NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	svc := NewService(database, jwt)

	// Anti-pre-hijacking: conta existente com e-mail não verificado não vincula.
	if _, err := svc.LoginOAuth(ctx, "google", "sub-123", email, true, "Nome Google", "https://pic"); !errors.Is(err, ErrOAuthLinkUnverified) {
		t.Fatalf("esperava ErrOAuthLinkUnverified, veio %v", err)
	}
	if _, err := database.Svc.Exec(ctx, `update core.users set email_verified=true where id=$1::uuid`, user); err != nil {
		t.Fatal(err)
	}
	sess, err := svc.LoginOAuth(ctx, "google", "sub-123", email, true, "Nome Google", "https://pic")
	if err != nil {
		t.Fatalf("primeiro login: %v", err)
	}
	if sess.AccessToken == "" || sess.RefreshToken == "" {
		t.Fatal("sessão sem tokens")
	}
	if sess.User.Email != email {
		t.Fatalf("email = %q", sess.User.Email)
	}
	if len(sess.Memberships) != 1 || sess.Tenant.ID != tenant {
		t.Fatalf("memberships = %+v tenant=%+v", sess.Memberships, sess.Tenant)
	}

	var verified bool
	if err := database.Svc.QueryRow(ctx, `select email_verified from core.users where id=$1::uuid`, user).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if !verified {
		t.Fatal("email_verified não foi marcado")
	}
	var name string
	if err := database.Svc.QueryRow(ctx, `select coalesce(name,'') from core.users where id=$1::uuid`, user).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "Nome Google" {
		t.Fatalf("nome = %q", name)
	}

	// Segundo login pelo mesmo sub: usa a identidade já vinculada.
	if _, err := svc.LoginOAuth(ctx, "google", "sub-123", "outro@example.invalid", true, "", ""); err != nil {
		t.Fatalf("segundo login: %v", err)
	}

	// E-mail sem usuário: cadastro público continua desabilitado.
	if _, err := svc.LoginOAuth(ctx, "google", "sub-999", "nao-existe@example.invalid", true, "", ""); !errors.Is(err, ErrOAuthUserNotFound) {
		t.Fatalf("esperava ErrOAuthUserNotFound, veio %v", err)
	}
}
