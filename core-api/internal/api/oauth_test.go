package api

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testKeySet(t *testing.T) (*keySet, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	doc := jwksDoc{Keys: []jwk{{
		Kty: "RSA", Alg: "RS256", Use: "sig", Kid: "test",
		N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	return newKeySet(srv.URL), key
}

func signTestIDToken(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
	tok.Header["kid"] = "test"
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseIDToken(t *testing.T) {
	ks, key := testKeySet(t)
	raw := signTestIDToken(t, key, map[string]any{
		"sub": "123", "email": "a@b.com", "email_verified": true,
		"name": "Ana", "picture": "https://x/y.png",
		"aud": "client-id", "iss": "https://accounts.google.com",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	c, err := parseIDToken(raw, ks)
	if err != nil {
		t.Fatal(err)
	}
	if c.Sub != "123" || c.Email != "a@b.com" || c.Name != "Ana" {
		t.Fatalf("claims = %+v", c)
	}
	if !c.emailOK() {
		t.Error("email deveria estar verificado")
	}
	if !c.audOK("client-id") {
		t.Error("aud deveria casar")
	}
	if c.audOK("outro") {
		t.Error("aud não deveria casar")
	}
}

func TestParseIDTokenEmailString(t *testing.T) {
	ks, key := testKeySet(t)
	raw := signTestIDToken(t, key, map[string]any{
		"sub": "1", "email": "x@y.com", "email_verified": "true",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	c, err := parseIDToken(raw, ks)
	if err != nil {
		t.Fatal(err)
	}
	if !c.emailOK() {
		t.Error("email_verified string \"true\" deveria valer")
	}
}

func TestParseIDTokenRejectsInvalid(t *testing.T) {
	ks, key := testKeySet(t)
	if _, err := parseIDToken("a.b", ks); err == nil {
		t.Fatal("esperava erro de formato")
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wrong := signTestIDToken(t, other, map[string]any{
		"sub": "1", "email": "x@y.com", "email_verified": true,
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	if _, err := parseIDToken(wrong, ks); err == nil {
		t.Fatal("esperava erro de assinatura")
	}

	expired := signTestIDToken(t, key, map[string]any{
		"sub": "1", "email": "x@y.com", "email_verified": true,
		"exp": time.Now().Add(-time.Hour).Unix(),
	})
	if _, err := parseIDToken(expired, ks); err == nil {
		t.Fatal("esperava erro de expiração")
	}

	none := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"sub": "1"})
	none.Header["kid"] = "test"
	rawNone, _ := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if _, err := parseIDToken(rawNone, ks); err == nil {
		t.Fatal("esperava erro para alg none")
	}

	unknown := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": "1", "email": "x@y.com", "email_verified": true,
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	unknown.Header["kid"] = "outro"
	rawUnknown, err := unknown.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseIDToken(rawUnknown, ks); err == nil {
		t.Fatal("esperava erro para kid desconhecido")
	}
}
