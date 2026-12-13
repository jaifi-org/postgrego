package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/postgrego/postgrego/core-api/internal/auth"
	dbpkg "github.com/postgrego/postgrego/core-api/internal/db"
)

// Fluxo HTTP completo do OAuth com um Google simulado (token endpoint local).
// Roda só com CORE_TEST_DSN.
func TestGoogleOAuthFlowIntegration(t *testing.T) {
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
	ks, signingKey := testKeySet(t)

	const tenant = "77777777-7777-7777-7777-777777777777"
	const user = "88888888-8888-8888-8888-888888888888"
	const email = "oauth-flow@example.invalid"
	clean := func() {
		_, _ = database.Svc.Exec(ctx, `delete from core.refresh_tokens where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.user_identities where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenant_members where user_id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.users where id = $1::uuid`, user)
		_, _ = database.Svc.Exec(ctx, `delete from core.tenants where id = $1::uuid`, tenant)
		_, _ = database.Svc.Exec(ctx, `delete from core.oauth_states where state like 'glogin_%'`)
	}
	clean()
	defer clean()

	for _, q := range []string{
		`insert into core.tenants (id, slug, name) values ('` + tenant + `', 'oauth-flow', 'OAuth Flow')`,
		`insert into core.users (id, email, name, email_verified) values ('` + user + `', '` + email + `', 'Flow', true)`,
		`insert into core.tenant_members (tenant_id, user_id, role) values ('` + tenant + `', '` + user + `', 'owner')`,
	} {
		if _, err := database.Svc.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "code-ok" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := signTestIDToken(t, signingKey, map[string]any{
			"sub": "sub-flow", "email": email, "email_verified": true,
			"name": "Flow Google", "aud": "client-id",
			"iss": "https://accounts.google.com", "exp": time.Now().Add(time.Hour).Unix(),
		})
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": id})
	}))
	defer google.Close()

	jwt := auth.NewManager([]byte("01234567890123456789012345678901"), "postgrego", 15*time.Minute)
	srv := &Server{
		DB:   database,
		Auth: auth.NewService(database, jwt),
		JWT:  jwt,
		Log:  slog.Default(),
		OAuth: &OAuthConfig{
			ClientID: "client-id", ClientSecret: "secret",
			RedirectURI: "https://app.example.com/cb", AppURL: "https://app.example.com",
			AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: google.URL,
			Keys: ks,
		},
	}
	handler := srv.Routes()

	// 1) start: 302 para o Google com state + PKCE e cookie de binding.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/auth/oauth/google/start", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("start status = %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	if !strings.HasPrefix(state, "glogin_") || loc.Query().Get("code_challenge") == "" {
		t.Fatalf("start location = %s", loc)
	}
	var stateCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == oauthStateCookie {
			stateCookie = c
		}
	}
	if stateCookie == nil || stateCookie.Value != state {
		t.Fatalf("cookie de state ausente ou divergente: %+v", stateCookie)
	}
	if !stateCookie.HttpOnly || stateCookie.Path != oauthStatePath ||
		stateCookie.MaxAge != oauthStateMaxAge ||
		stateCookie.SameSite != http.SameSiteLaxMode || !stateCookie.Secure {
		t.Fatalf("atributos do cookie: %+v", stateCookie)
	}

	// 2) callback sem o cookie (link copiado): falha e não consome o state.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/oauth/google/callback?code=code-ok&state="+url.QueryEscape(state), nil)
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Header().Get("Location"), "error=state_invalido") {
		t.Fatalf("sem cookie location = %s", rec.Header().Get("Location"))
	}
	var used *time.Time
	if err := database.Svc.QueryRow(ctx,
		`select used_at from core.oauth_states where state = $1`, state).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != nil {
		t.Fatal("state não deveria ter sido consumido pelo callback sem cookie")
	}

	// 3) callback com cookie divergente: falha.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/oauth/google/callback?code=code-ok&state="+url.QueryEscape(state), nil)
	req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: "glogin_outro"})
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Header().Get("Location"), "error=state_invalido") {
		t.Fatalf("cookie divergente location = %s", rec.Header().Get("Location"))
	}

	// 4) callback: cookie correto, troca o code e devolve tokens no fragmento.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/oauth/google/callback?code=code-ok&state="+url.QueryEscape(state), nil)
	req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: state})
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("callback status = %d", rec.Code)
	}
	dest := rec.Header().Get("Location")
	if !strings.HasPrefix(dest, "https://app.example.com/auth#") || !strings.Contains(dest, "access_token=") {
		t.Fatalf("callback location = %s", dest)
	}
	frag, _ := url.ParseQuery(strings.SplitN(dest, "#", 2)[1])
	access := frag.Get("access_token")
	if access == "" {
		t.Fatal("sem access_token")
	}
	claims, err := jwt.Parse(access)
	if err != nil {
		t.Fatalf("token inválido: %v", err)
	}
	if claims.Subject != user {
		t.Fatalf("subject = %s", claims.Subject)
	}

	// 5) replay do mesmo state (mesmo cookie) falha: uso único.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/oauth/google/callback?code=code-ok&state="+url.QueryEscape(state), nil)
	req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: state})
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Header().Get("Location"), "error=state_invalido") {
		t.Fatalf("replay location = %s", rec.Header().Get("Location"))
	}

	// 6) state inexistente com cookie qualquer: falha.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/auth/oauth/google/callback?code=x&state=glogin_invalido", nil)
	req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: "glogin_invalido"})
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Header().Get("Location"), "error=state_invalido") {
		t.Fatalf("state inválido location = %s", rec.Header().Get("Location"))
	}
}
