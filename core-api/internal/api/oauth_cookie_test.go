package api

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func oauthTestServer() *Server {
	return &Server{
		Log: slog.Default(),
		OAuth: &OAuthConfig{
			ClientID: "client-id", ClientSecret: "secret",
			RedirectURI: "https://app.example.com/cb",
			AppURL:      "https://app.example.com",
			AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:    "https://oauth2.googleapis.com/token",
		},
	}
}

// O callback só vale no navegador que guardou o cookie do state. Sem cookie
// (link copiado por atacante) falha antes de qualquer consulta ao banco.
func TestOAuthCallbackRequiresStateCookie(t *testing.T) {
	srv := oauthTestServer()
	h := srv.Routes()

	for _, tc := range []struct {
		name   string
		cookie string
	}{
		{"sem cookie", ""},
		{"cookie divergente", "glogin_outro_state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet,
				"/auth/oauth/google/callback?code=code-ok&state=glogin_abc", nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: tc.cookie})
			}
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d", rec.Code)
			}
			loc := rec.Header().Get("Location")
			if !strings.Contains(loc, "error=state_invalido") {
				t.Fatalf("location = %s", loc)
			}
			// O cookie deve ser limpo mesmo no erro.
			set := rec.Header().Values("Set-Cookie")
			if len(set) == 0 || !strings.Contains(strings.Join(set, ";"), oauthStateCookie+"=") ||
				!strings.Contains(strings.Join(set, ";"), "Max-Age=0") {
				t.Fatalf("cookie não foi limpo: %v", set)
			}
		})
	}
}

func TestRandB64Failure(t *testing.T) {
	orig := randRead
	randRead = func([]byte) (int, error) { return 0, errors.New("entropia indisponível") }
	t.Cleanup(func() { randRead = orig })

	if v, err := randB64(16); err == nil || v != "" {
		t.Fatalf("esperava erro e valor vazio, veio %q / %v", v, err)
	}
}

func TestRandB64Shape(t *testing.T) {
	v, err := randB64(24)
	if err != nil {
		t.Fatal(err)
	}
	// base64.RawURLEncoding de 24 bytes = 32 caracteres.
	if len(v) != 32 {
		t.Fatalf("tamanho inesperado: %d (%q)", len(v), v)
	}
}
