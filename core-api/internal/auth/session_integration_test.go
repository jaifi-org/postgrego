package auth

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	dbpkg "github.com/postgrego/postgrego/core-api/internal/db"
)

// Sessão: troca de senha revoga refresh tokens e SessionActive detecta ban,
// tenant inativo e perda de vínculo. Roda só com CORE_TEST_DSN.
func TestSessionAndPasswordChangeIntegration(t *testing.T) {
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

	const tenant = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const user = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	const email = "sessao-teste@example.invalid"
	clean := func() {
		_, _ = database.Svc.Exec(ctx, `delete from core.refresh_tokens where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenant_members where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.users where id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenants where id = $1::uuid`, tenant)
	}
	clean()
	defer clean()

	hash, err := HashPassword("senha-atual-123")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`insert into core.tenants (id, slug, name) values ('` + tenant + `', 'sessao-teste', 'Sessao Test')`,
		`insert into core.users (id, email, name, password_hash, email_verified)
		 values ('` + user + `', '` + email + `', 'Sessao', '` + hash + `', true)`,
		`insert into core.tenant_members (tenant_id, user_id, role) values ('` + tenant + `', '` + user + `', 'owner')`,
		`insert into core.refresh_tokens (user_id, family_id, tenant_id, token_hash, expires_at)
		 values ('` + user + `', gen_random_uuid(), '` + tenant + `', 'hash-sessao', now() + interval '1 day')`,
	} {
		if _, err := database.Svc.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	jwt := NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	svc := NewService(database, jwt)

	// SessionActive: tudo ativo.
	if err := svc.SessionActive(ctx, user, tenant, "owner"); err != nil {
		t.Fatalf("sessão ativa: %v", err)
	}
	// Papel diferente do gravado é sessão inválida.
	if err := svc.SessionActive(ctx, user, tenant, "member"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("papel divergente: esperava ErrInvalidToken, veio %v", err)
	}
	// Vínculo removido é sessão inválida.
	if _, err := database.Svc.Exec(ctx,
		`delete from core.tenant_members where tenant_id=$1::uuid and user_id=$2::uuid`, tenant, user); err != nil {
		t.Fatal(err)
	}
	if err := svc.SessionActive(ctx, user, tenant); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("sem vínculo: esperava ErrInvalidToken, veio %v", err)
	}
	if _, err := database.Svc.Exec(ctx,
		`insert into core.tenant_members (tenant_id, user_id, role) values ($1::uuid, $2::uuid, 'owner')`,
		tenant, user); err != nil {
		t.Fatal(err)
	}

	// Usuário desabilitado.
	if _, err := database.Svc.Exec(ctx, `update core.users set disabled_at = now() where id=$1::uuid`, user); err != nil {
		t.Fatal(err)
	}
	if err := svc.SessionActive(ctx, user, tenant); !errors.Is(err, ErrDisabled) {
		t.Fatalf("desabilitado: esperava ErrDisabled, veio %v", err)
	}
	if _, err := database.Svc.Exec(ctx, `update core.users set disabled_at = null where id=$1::uuid`, user); err != nil {
		t.Fatal(err)
	}

	// Tenant inativo.
	if _, err := database.Svc.Exec(ctx, `update core.tenants set status = 'paused' where id=$1::uuid`, tenant); err != nil {
		t.Fatal(err)
	}
	if err := svc.SessionActive(ctx, user, tenant); !errors.Is(err, ErrTenantInactive) {
		t.Fatalf("tenant inativo: esperava ErrTenantInactive, veio %v", err)
	}
	if _, err := database.Svc.Exec(ctx, `update core.tenants set status = 'active' where id=$1::uuid`, tenant); err != nil {
		t.Fatal(err)
	}

	// Senha errada não revoga nada.
	if err := svc.ChangePassword(ctx, user, "senha-errada-999", "nova-senha-123"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("senha atual errada: esperava ErrWrongPassword, veio %v", err)
	}
	var tokens int
	if err := database.Svc.QueryRow(ctx,
		`select count(*) from core.refresh_tokens where user_id=$1::uuid`, user).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 1 {
		t.Fatalf("senha errada não pode revogar: tokens=%d", tokens)
	}

	// Troca válida revoga todos os refresh tokens na mesma transação.
	if err := svc.ChangePassword(ctx, user, "senha-atual-123", "nova-senha-123"); err != nil {
		t.Fatalf("troca de senha: %v", err)
	}
	if err := database.Svc.QueryRow(ctx,
		`select count(*) from core.refresh_tokens where user_id=$1::uuid`, user).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 0 {
		t.Fatalf("refresh tokens deveriam ser revogados: %d restantes", tokens)
	}
	var newHash string
	if err := database.Svc.QueryRow(ctx,
		`select password_hash from core.users where id=$1::uuid`, user).Scan(&newHash); err != nil {
		t.Fatal(err)
	}
	if ok, _ := VerifyPassword("nova-senha-123", newHash); !ok {
		t.Fatal("senha não foi trocada")
	}
}
