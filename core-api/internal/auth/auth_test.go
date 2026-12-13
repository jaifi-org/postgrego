package auth

import (
	"strings"
	"testing"
	"time"
)

func TestArgon2RoundTrip(t *testing.T) {
	hash, err := HashPassword("senha-secreta-123")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Fatalf("formato inesperado: %s", hash)
	}
	ok, rehash := VerifyPassword("senha-secreta-123", hash)
	if !ok || rehash {
		t.Fatalf("verificação falhou (ok=%v rehash=%v)", ok, rehash)
	}
	if ok, _ := VerifyPassword("senha-errada", hash); ok {
		t.Fatal("aceitou senha errada")
	}
}

// Hashes bcrypt herdados do Supabase devem continuar funcionando e pedir rehash.
func TestBcryptLegacy(t *testing.T) {
	// "$2a$" de uma senha conhecida ("teste123"), gerado com bcrypt cost 10.
	const legacy = "$2a$10$W0lbx4wZP.LNK11HS2IFb.zDJhM9ZfzEulgqWvXZyTXdQ596X3mKq"
	ok, rehash := VerifyPassword("teste123", legacy)
	if !ok {
		t.Fatal("bcrypt legado não validou")
	}
	if !rehash {
		t.Fatal("bcrypt deveria pedir rehash para argon2id")
	}
	if ok, _ := VerifyPassword("outra", legacy); ok {
		t.Fatal("bcrypt aceitou senha errada")
	}
}

func TestUnknownFormat(t *testing.T) {
	if ok, rehash := VerifyPassword("x", "plain"); ok || rehash {
		t.Fatal("formato desconhecido deveria falhar")
	}
}

func TestJWTIssueParse(t *testing.T) {
	m := NewManager([]byte("0123456789abcdef0123456789abcdef"), "postgrego", 15*time.Minute)
	tok, exp, err := m.Issue("user-1", "tenant-1", "owner")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if time.Until(exp) < 14*time.Minute {
		t.Fatalf("expiração curta demais: %v", exp)
	}
	c, err := m.Parse(tok)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.Subject != "user-1" || c.TenantID != "tenant-1" || c.Role != "owner" {
		t.Fatalf("claims inesperadas: %+v", c)
	}
}

func TestJWTRejectsWrongKeyAndIssuer(t *testing.T) {
	m := NewManager([]byte("0123456789abcdef0123456789abcdef"), "postgrego", time.Minute)
	tok, _, err := m.Issue("u", "t", "member")
	if err != nil {
		t.Fatal(err)
	}
	other := NewManager([]byte("ffffffffffffffffffffffffffffffff"), "postgrego", time.Minute)
	if _, err := other.Parse(tok); err == nil {
		t.Fatal("aceitou token assinado com outra chave")
	}
	otherIss := NewManager([]byte("0123456789abcdef0123456789abcdef"), "outro", time.Minute)
	if _, err := otherIss.Parse(tok); err == nil {
		t.Fatal("aceitou token de outro issuer")
	}
}

func TestJWTExpired(t *testing.T) {
	m := NewManager([]byte("0123456789abcdef0123456789abcdef"), "postgrego", -time.Minute)
	tok, _, err := m.Issue("u", "t", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Parse(tok); err == nil {
		t.Fatal("aceitou token expirado")
	}
}

func TestRefreshTokenOpaque(t *testing.T) {
	raw, hash, err := NewRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 40 {
		t.Fatalf("token curto: %q", raw)
	}
	if string(hash) == raw {
		t.Fatal("hash não deve ser o token")
	}
	if string(HashToken(raw)) != string(hash) {
		t.Fatal("hash não determinístico")
	}
}
