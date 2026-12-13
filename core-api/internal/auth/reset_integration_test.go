package auth

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	dbpkg "github.com/postgrego/postgrego/core-api/internal/db"
)

func TestPasswordResetIntegration(t *testing.T) {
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

	const tenant = "99999999-9999-9999-9999-999999999999"
	const user = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const email = "reset-test@example.invalid"
	clean := func() {
		_, _ = database.Svc.Exec(ctx, `delete from core.password_resets where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.refresh_tokens where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenant_members where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.users where id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenants where id = $1::uuid`, tenant)
	}
	clean()
	defer clean()

	for _, q := range []string{
		`insert into core.tenants (id, slug, name) values ('` + tenant + `', 'reset-test', 'Reset Test')`,
		`insert into core.users (id, email, name) values ('` + user + `', '` + email + `', 'Reset')`,
		`insert into core.tenant_members (tenant_id, user_id, role) values ('` + tenant + `', '` + user + `', 'owner')`,
		`insert into core.refresh_tokens (user_id, family_id, tenant_id, token_hash, expires_at)
		 values ('` + user + `', gen_random_uuid(), '` + tenant + `', 'hash-x', now() + interval '1 day')`,
	} {
		if _, err := database.Svc.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	jwt := NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	svc := NewService(database, jwt)

	_, _, token, err := svc.CreatePasswordReset(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if token == "" {
		t.Fatal("token vazio para e-mail existente")
	}
	// E-mail desconhecido não gera token nem erro (anti-enumeração).
	if _, _, tok, err := svc.CreatePasswordReset(ctx, "ninguem@example.invalid"); err != nil || tok != "" {
		t.Fatalf("e-mail desconhecido: token=%q err=%v", tok, err)
	}

	if err := svc.ResetPasswordWithToken(ctx, token, "novasenha123"); err != nil {
		t.Fatalf("reset: %v", err)
	}
	var hash string
	if err := database.Svc.QueryRow(ctx, `select password_hash from core.users where id=$1::uuid`, user).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if ok, _ := VerifyPassword("novasenha123", hash); !ok {
		t.Fatal("senha não foi trocada")
	}
	var sessions int
	if err := database.Svc.QueryRow(ctx, `select count(*) from core.refresh_tokens where user_id=$1::uuid`, user).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("sessões não revogadas: %d", sessions)
	}
	// Token é de uso único.
	if err := svc.ResetPasswordWithToken(ctx, token, "outra12345"); !errors.Is(err, ErrResetInvalid) {
		t.Fatalf("reuso deveria falhar, veio %v", err)
	}
}
