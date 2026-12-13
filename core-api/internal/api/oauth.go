package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/postgrego/postgrego/core-api/internal/auth"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
)

// OAuthConfig é a configuração do login Google. Vazio = recurso desligado.
type OAuthConfig struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	AppURL       string
	AuthURL      string
	TokenURL     string
	JWKSURL      string
	Keys         *keySet
}

func (c *OAuthConfig) Enabled() bool {
	return c != nil && c.ClientID != "" && c.ClientSecret != "" && c.RedirectURI != "" && c.AppURL != ""
}

// randRead é variável para permitir testar a falha de crypto/rand sem depender
// de uma entropia quebrada no host.
var randRead = rand.Read

func randB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := randRead(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Cookie que amarra o state ao navegador que iniciou o fluxo. Sem ele, um link
// de callback copiado por um atacante logaria a vítima na conta dele (login
// CSRF).
const (
	oauthStateCookie = "glogin_state"
	oauthStatePath   = "/auth/oauth/google"
	oauthStateMaxAge = 600
)

func (s *Server) oauthSecure() bool {
	base := s.OAuth.AppURL
	if base == "" {
		base = s.AppURL
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(base)), "https://")
}

func (s *Server) setStateCookie(w http.ResponseWriter, state string) {
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookie,
		Value:    state,
		Path:     oauthStatePath,
		MaxAge:   oauthStateMaxAge,
		HttpOnly: true,
		Secure:   s.oauthSecure(),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearStateCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookie,
		Value:    "",
		Path:     oauthStatePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.oauthSecure(),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) oauthFail(w http.ResponseWriter, r *http.Request, code string) {
	dest := strings.TrimRight(s.OAuth.AppURL, "/") + "/auth?error=" + url.QueryEscape(code)
	http.Redirect(w, r, dest, http.StatusFound)
}

// GET /auth/oauth/google/start — cria state + PKCE e manda para o Google.
func (s *Server) oauthGoogleStart(w http.ResponseWriter, r *http.Request) {
	if !s.OAuth.Enabled() {
		s.oauthFail(w, r, "oauth_nao_configurado")
		return
	}
	if s.OAuthLimiter != nil {
		ip := httpx.ClientIPWithTrusted(r, s.TrustedProxies)
		if retry, ok := s.OAuthLimiter.Reserve("", ip); !ok {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retry/time.Second)+1))
			httpx.Error(w, http.StatusTooManyRequests, "too_many_attempts", "muitas tentativas; tente novamente mais tarde")
			return
		}
	}
	raw, err := randB64(24)
	if err != nil {
		s.Log.Error("oauth: gerar state", "err", err)
		s.oauthFail(w, r, "oauth_indisponivel")
		return
	}
	state := "glogin_" + raw
	verifier, err := randB64(48)
	if err != nil {
		s.Log.Error("oauth: gerar PKCE", "err", err)
		s.oauthFail(w, r, "oauth_indisponivel")
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if _, err := s.DB.Svc.Exec(ctx, `
		insert into core.oauth_states (state, provider, redirect_to, code_verifier, expires_at)
		values ($1, 'google', '/auth', $2, now() + interval '10 minutes')`,
		state, verifier); err != nil {
		s.Log.Error("oauth: gravar state", "err", err)
		s.oauthFail(w, r, "oauth_indisponivel")
		return
	}
	s.setStateCookie(w, state)

	// Limpeza best-effort: sem isso a tabela cresceria um row por clique em
	// "entrar com Google". Timeout curto para não segurar o redirect.
	pctx, pcancel := context.WithTimeout(r.Context(), 2*time.Second)
	if _, err := s.DB.Svc.Exec(pctx, `delete from core.oauth_states where expires_at < now()`); err != nil {
		s.Log.Warn("oauth: limpar states expirados", "err", err)
	}
	pcancel()

	q := url.Values{
		"client_id":             {s.OAuth.ClientID},
		"redirect_uri":          {s.OAuth.RedirectURI},
		"response_type":         {"code"},
		"scope":                 {"openid email profile"},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"prompt":                {"select_account"},
		"access_type":           {"online"},
	}
	http.Redirect(w, r, s.OAuth.AuthURL+"?"+q.Encode(), http.StatusFound)
}

type googleClaims struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified any    `json:"email_verified"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
	Aud           any    `json:"aud"`
	Iss           string `json:"iss"`
	Exp           int64  `json:"exp"`
}

func (c googleClaims) emailOK() bool {
	switch v := c.EmailVerified.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

func (c googleClaims) audOK(clientID string) bool {
	switch v := c.Aud.(type) {
	case string:
		return v == clientID
	case []any:
		for _, x := range v {
			if fmt.Sprint(x) == clientID {
				return true
			}
		}
	}
	return false
}

func parseIDToken(raw string, ks *keySet) (googleClaims, error) {
	var c googleClaims
	if ks == nil {
		return c, errors.New("JWKS não configurado")
	}
	tok, err := jwt.Parse(raw, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("id_token sem kid")
		}
		return ks.key(context.Background(), kid)
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithLeeway(30*time.Second))
	if err != nil {
		return c, err
	}
	if !tok.Valid {
		return c, errors.New("id_token inválido")
	}
	claims, ok := tok.Claims.(jwt.MapClaims)
	if !ok {
		return c, errors.New("claims inválidas")
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return c, err
	}
	return c, nil
}

// NewKeySet é usado pelo main para montar o cache JWKS do OAuth.
func NewKeySet(url string) *keySet { return newKeySet(url) }

// GET /auth/oauth/google/callback — troca o code, valida o id_token e emite a
// sessão do CRM. Redireciona para o app com os tokens no fragmento (não vão
// para o log do servidor).
func (s *Server) oauthGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if !s.OAuth.Enabled() {
		s.oauthFail(w, r, "oauth_nao_configurado")
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		s.oauthFail(w, r, "google_"+e)
		return
	}
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if !strings.HasPrefix(state, "glogin_") || code == "" {
		s.oauthFail(w, r, "parametros_ausentes")
		return
	}

	// O state só vale se veio no mesmo navegador que iniciou o fluxo. Sem isso,
	// um callback copiado por um atacante autenticaria a vítima na conta dele.
	cookie, err := r.Cookie(oauthStateCookie)
	if err != nil || cookie.Value == "" ||
		subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		s.clearStateCookie(w)
		s.oauthFail(w, r, "state_invalido")
		return
	}
	// State é de uso único no navegador: limpa já, valendo para sucesso e erro.
	s.clearStateCookie(w)

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	var verifier string
	err = s.DB.Svc.QueryRow(ctx, `
		select code_verifier from core.oauth_states
		 where state = $1 and provider = 'google' and used_at is null and expires_at > now()`,
		state).Scan(&verifier)
	if err != nil {
		s.oauthFail(w, r, "state_invalido")
		return
	}
	if _, err := s.DB.Svc.Exec(ctx, `update core.oauth_states set used_at = now() where state = $1`, state); err != nil {
		s.Log.Error("oauth: consumir state", "err", err)
	}

	form := url.Values{
		"code":          {code},
		"client_id":     {s.OAuth.ClientID},
		"client_secret": {s.OAuth.ClientSecret},
		"redirect_uri":  {s.OAuth.RedirectURI},
		"grant_type":    {"authorization_code"},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.OAuth.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		s.oauthFail(w, r, "oauth_falhou")
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.Log.Error("oauth: token", "err", err)
		s.oauthFail(w, r, "oauth_falhou")
		return
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		s.Log.Error("oauth: token HTTP", "status", res.StatusCode, "body", strings.TrimSpace(string(raw)))
		s.oauthFail(w, r, "oauth_recusado")
		return
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.IDToken == "" {
		s.oauthFail(w, r, "oauth_sem_id_token")
		return
	}

	claims, err := parseIDToken(tok.IDToken, s.OAuth.Keys)
	if err != nil {
		s.oauthFail(w, r, "id_token_invalido")
		return
	}
	if claims.Iss != "accounts.google.com" && claims.Iss != "https://accounts.google.com" {
		s.oauthFail(w, r, "emissor_invalido")
		return
	}
	if !claims.audOK(s.OAuth.ClientID) {
		s.oauthFail(w, r, "audiencia_invalida")
		return
	}
	if claims.Exp > 0 && time.Now().Unix() > claims.Exp {
		s.oauthFail(w, r, "id_token_expirado")
		return
	}
	if claims.Sub == "" || claims.Email == "" || !claims.emailOK() {
		s.oauthFail(w, r, "email_nao_verificado")
		return
	}

	sess, err := s.Auth.LoginOAuth(ctx, "google", claims.Sub, claims.Email, true, claims.Name, claims.Picture)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrOAuthUserNotFound):
			s.oauthFail(w, r, "conta_nao_encontrada")
		case errors.Is(err, auth.ErrOAuthLinkUnverified):
			s.oauthFail(w, r, "conta_nao_verificada")
		case errors.Is(err, auth.ErrDisabled):
			s.oauthFail(w, r, "conta_desabilitada")
		case errors.Is(err, auth.ErrForbidden):
			s.oauthFail(w, r, "sem_escritorio")
		default:
			s.Log.Error("oauth: login", "err", err)
			s.oauthFail(w, r, "oauth_falhou")
		}
		return
	}

	dest := strings.TrimRight(s.OAuth.AppURL, "/") + "/auth" +
		"#access_token=" + url.QueryEscape(sess.AccessToken) +
		"&refresh_token=" + url.QueryEscape(sess.RefreshToken) +
		"&expires_in=" + fmt.Sprint(sess.ExpiresIn) +
		"&token_type=bearer"
	http.Redirect(w, r, dest, http.StatusFound)
}
