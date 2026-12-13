package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/postgrego/postgrego/core-api/internal/auth"
	"github.com/postgrego/postgrego/core-api/internal/db"
	"github.com/postgrego/postgrego/core-api/internal/events"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
	"github.com/postgrego/postgrego/core-api/internal/mail"
	"github.com/postgrego/postgrego/core-api/internal/storage"
)

type Server struct {
	DB        *db.DB
	Auth      *auth.Service
	JWT       *auth.Manager
	Store     *storage.Store
	Service   []byte
	Log       *slog.Logger
	Tables    map[string]TableDef
	Buckets   map[string]BucketDef
	Events    *events.Hub
	Types     map[string]map[string]string
	MaxUpload int64
	Version   string
	OAuth     *OAuthConfig
	Mail      *mail.Mailer
	AppURL    string
	// PublicBase é a origem pública usada nos links assinados (ex.:
	// https://app.example.com). Vazio = derivar da requisição.
	PublicBase string
	// LoginLimiter, ResetLimiter e OAuthLimiter protegem, respectivamente,
	// /auth/login, /auth/forgot e /auth/oauth/google/start.
	LoginLimiter   *auth.LoginLimiter
	ResetLimiter   *auth.LoginLimiter
	OAuthLimiter   *auth.LoginLimiter
	TrustedProxies []*net.IPNet

	// Cache curto de SessionActive: evita consultar o banco em toda requisição
	// sem deixar um ban/exclusão demorar o TTL inteiro do access token.
	sessMu    sync.Mutex
	sessCache map[string]sessionCacheEntry
}

type sessionCacheEntry struct {
	err error
	exp time.Time
}

const (
	sessionCacheTTL = 10 * time.Second
	sessionCacheMax = 8192
)

type ctxKey int

const principalKey ctxKey = 1

// principal é o resultado da autenticação: usuário (JWT) ou servidor (service key).
type principal struct {
	claims  *auth.Claims
	service bool
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("POST /auth/login", s.login)
	mux.HandleFunc("POST /auth/refresh", s.refresh)
	mux.HandleFunc("POST /auth/logout", s.logout)
	mux.HandleFunc("GET /auth/oauth/google/start", s.oauthGoogleStart)
	mux.HandleFunc("GET /auth/oauth/google/callback", s.oauthGoogleCallback)
	mux.HandleFunc("POST /auth/forgot", s.forgotPassword)
	mux.HandleFunc("POST /auth/reset", s.resetPassword)

	mux.Handle("GET /auth/me", s.authMW(http.HandlerFunc(s.me)))
	mux.Handle("GET /events", s.authMW(http.HandlerFunc(s.streamEvents)))
	mux.Handle("POST /auth/password", s.authMW(http.HandlerFunc(s.changePassword)))

	mux.Handle("GET /api/data/{table}", s.authMW(http.HandlerFunc(s.listData)))
	mux.Handle("POST /api/data/{table}", s.authMW(http.HandlerFunc(s.createData)))
	mux.Handle("PATCH /api/data/{table}", s.authMW(http.HandlerFunc(s.patchDataBulk)))
	mux.Handle("DELETE /api/data/{table}", s.authMW(http.HandlerFunc(s.deleteDataBulk)))
	mux.Handle("GET /api/data/{table}/{id}", s.authMW(http.HandlerFunc(s.getData)))
	mux.Handle("PATCH /api/data/{table}/{id}", s.authMW(http.HandlerFunc(s.patchData)))
	mux.Handle("DELETE /api/data/{table}/{id}", s.authMW(http.HandlerFunc(s.deleteData)))

	s.adminRoutes(mux)

	// Buckets marcados como públicos no manifesto são servidos sem
	// Authorization (mesma semântica de storage público).
	mux.HandleFunc("GET /public/files/{bucket}/{path...}", s.publicFile)

	mux.Handle("GET /api/files/{bucket}/{path...}", s.authMW(http.HandlerFunc(s.downloadFile)))
	mux.Handle("PUT /api/files/{bucket}/{path...}", s.authMW(http.HandlerFunc(s.uploadFile)))
	mux.Handle("DELETE /api/files/{bucket}/{path...}", s.authMW(http.HandlerFunc(s.deleteFile)))
	mux.Handle("POST /api/files/sign/{bucket}/{path...}", s.authMW(http.HandlerFunc(s.signedURL)))
	// Link assinado: sem Authorization, assinatura HMAC no query.
	mux.HandleFunc("GET /signed/files/{bucket}/{path...}", s.signedFile)

	return mux
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	c := claims(r)
	if c == nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "endpoint de usuário")
		return
	}
	if s.Events == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "events_off", "eventos indisponíveis")
		return
	}
	s.Events.ServeSSE(w, r, c.TenantID)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.DB.Ping(ctx); err != nil {
		httpx.Error(w, http.StatusServiceUnavailable, "db_unavailable", "banco indisponível")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": s.Version,
		"time":    time.Now().UTC(),
	})
}

// --- auth handlers ---

type loginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Tenant   string `json:"tenant_id,omitempty"`
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := httpx.Decode(w, r, &req, 8<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" || req.Password == "" {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "email e senha são obrigatórios")
		return
	}
	ip := httpx.ClientIPWithTrusted(r, s.TrustedProxies)
	if s.LoginLimiter != nil {
		// Reserva antes de verificar a senha: uma rajada paralela não fura o
		// limite (não há mais check-then-act).
		if retry, ok := s.LoginLimiter.Reserve(req.Email, ip); !ok {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retry/time.Second)+1))
			httpx.Error(w, http.StatusTooManyRequests, "too_many_attempts", "muitas tentativas; tente novamente mais tarde")
			return
		}
	}
	sess, err := s.Auth.Login(r.Context(), req.Email, req.Password, req.Tenant)
	if err != nil {
		if s.LoginLimiter != nil {
			// Falha de credencial mantém a reserva (conta para o limite).
			// Qualquer outro erro devolve a tentativa.
			if !errors.Is(err, auth.ErrInvalidCredentials) && !errors.Is(err, auth.ErrDisabled) {
				s.LoginLimiter.Cancel(req.Email, ip)
			}
		}
		s.authError(w, err)
		return
	}
	if s.LoginLimiter != nil {
		s.LoginLimiter.Success(req.Email, ip)
	}
	httpx.JSON(w, http.StatusOK, sess)
}

type tokenReq struct {
	RefreshToken string `json:"refresh_token"`
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	var req tokenReq
	if err := httpx.Decode(w, r, &req, 8<<10); err != nil || req.RefreshToken == "" {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "refresh_token obrigatório")
		return
	}
	sess, err := s.Auth.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		s.authError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, sess)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	var req tokenReq
	if err := httpx.Decode(w, r, &req, 8<<10); err != nil || req.RefreshToken == "" {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "refresh_token obrigatório")
		return
	}
	if err := s.Auth.Logout(r.Context(), req.RefreshToken); err != nil {
		s.Log.Error("logout", "err", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	c := claims(r)
	if c == nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "endpoint exclusivo de usuário")
		return
	}
	sess, err := s.Auth.Me(r.Context(), c.Subject)
	if err != nil {
		s.authError(w, err)
		return
	}
	sess.Tenant = auth.TenantInfo{ID: c.TenantID, Role: c.Role, Name: sess.Tenant.Name}
	httpx.JSON(w, http.StatusOK, sess)
}

type passwordReq struct {
	Current string `json:"current_password"`
	New     string `json:"new_password"`
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireUser(w, r) {
		return
	}
	var req passwordReq
	if err := httpx.Decode(w, r, &req, 8<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err := s.Auth.ChangePassword(r.Context(), claims(r).Subject, req.Current, req.New); err != nil {
		if errors.Is(err, auth.ErrWrongPassword) {
			httpx.Error(w, http.StatusForbidden, "wrong_password", "senha atual incorreta")
			return
		}
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	// Sessões antigas já foram revogadas no banco; derruba também o cache de
	// sessão para a próxima requisição reler o estado.
	s.InvalidateSession(claims(r).Subject)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) authError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		httpx.Error(w, http.StatusUnauthorized, "invalid_credentials", "credenciais inválidas")
	case errors.Is(err, auth.ErrInvalidToken):
		httpx.Error(w, http.StatusUnauthorized, "invalid_token", "sessão inválida ou expirada")
	case errors.Is(err, auth.ErrDisabled):
		httpx.Error(w, http.StatusForbidden, "account_disabled", "conta desabilitada")
	case errors.Is(err, auth.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "acesso negado")
	case errors.Is(err, auth.ErrHashBusy):
		w.Header().Set("Retry-After", "1")
		httpx.Error(w, http.StatusServiceUnavailable, "hash_busy", "tente novamente em instantes")
	default:
		s.Log.Error("auth", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "erro interno")
	}
}

// --- middleware de autenticação ---

// sessionCacheable indica quais resultados podem ser memorizados. Erros
// transitórios (banco) NÃO entram no cache: a próxima requisição tenta de novo.
func sessionCacheable(err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, auth.ErrDisabled),
		errors.Is(err, auth.ErrTenantInactive),
		errors.Is(err, auth.ErrInvalidToken),
		errors.Is(err, auth.ErrForbidden):
		return true
	}
	return false
}

// sessionActive consulta o estado da sessão com cache curto por
// usuário|tenant|papel. O cache evita um SELECT por requisição; o TTL de 10s
// limita a janela em que uma desativação ainda não é vista (InvalidateSession
// fecha essa janela para as ações feitas por esta instância).
func (s *Server) sessionActive(ctx context.Context, c *auth.Claims) error {
	if s.Auth == nil {
		return nil
	}
	key := c.Subject + "|" + c.TenantID + "|" + c.Role
	now := time.Now()

	s.sessMu.Lock()
	if e, ok := s.sessCache[key]; ok && now.Before(e.exp) {
		s.sessMu.Unlock()
		return e.err
	}
	s.sessMu.Unlock()

	err := s.Auth.SessionActive(ctx, c.Subject, c.TenantID, c.Role)
	if sessionCacheable(err) {
		s.sessMu.Lock()
		if s.sessCache == nil || len(s.sessCache) >= sessionCacheMax {
			s.pruneSessionsLocked(now)
		}
		s.sessCache[key] = sessionCacheEntry{err: err, exp: now.Add(sessionCacheTTL)}
		s.sessMu.Unlock()
	}
	return err
}

func (s *Server) pruneSessionsLocked(now time.Time) {
	if s.sessCache == nil {
		s.sessCache = make(map[string]sessionCacheEntry)
		return
	}
	for k, e := range s.sessCache {
		if !now.Before(e.exp) {
			delete(s.sessCache, k)
		}
	}
	if len(s.sessCache) >= sessionCacheMax {
		// Ainda cheio: descarta tudo. O pior caso é uma consulta a mais.
		s.sessCache = make(map[string]sessionCacheEntry)
	}
}

// InvalidateSession descarta o cache de um usuário. Deve ser chamado em
// desativação, exclusão e troca de senha.
func (s *Server) InvalidateSession(userID string) {
	if userID == "" {
		return
	}
	prefix := userID + "|"
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for k := range s.sessCache {
		if strings.HasPrefix(k, prefix) {
			delete(s.sessCache, k)
		}
	}
}

func (s *Server) authMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			httpx.Error(w, http.StatusUnauthorized, "unauthorized", "token ausente")
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))

		// Chamadas de serviço (service key) não têm usuário para revalidar.
		if len(s.Service) > 0 && subtle.ConstantTimeCompare([]byte(token), s.Service) == 1 {
			p := principal{service: true}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
			return
		}
		claims, err := s.JWT.Parse(token)
		if err != nil {
			httpx.Error(w, http.StatusUnauthorized, "invalid_token", "token inválido")
			return
		}
		// O access token tem 15 min; sem esta checagem, um ban/exclusão só
		// valeria depois de expirar.
		switch err := s.sessionActive(r.Context(), claims); {
		case err == nil:
		case errors.Is(err, auth.ErrDisabled):
			httpx.Error(w, http.StatusUnauthorized, "account_disabled", "conta desabilitada")
			return
		case errors.Is(err, auth.ErrTenantInactive):
			httpx.Error(w, http.StatusForbidden, "tenant_inactive", "escritório inativo")
			return
		case errors.Is(err, auth.ErrInvalidToken):
			httpx.Error(w, http.StatusUnauthorized, "invalid_token", "sessão inválida")
			return
		case errors.Is(err, auth.ErrForbidden):
			httpx.Error(w, http.StatusForbidden, "forbidden", "acesso negado")
			return
		default:
			if s.Log != nil {
				s.Log.Error("auth: validar sessão", "err", err)
			}
			httpx.Error(w, http.StatusServiceUnavailable, "auth_unavailable", "não foi possível validar a sessão")
			return
		}
		p := principal{claims: claims}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	})
}

func claims(r *http.Request) *auth.Claims {
	p, _ := r.Context().Value(principalKey).(principal)
	return p.claims
}

func isService(r *http.Request) bool {
	p, _ := r.Context().Value(principalKey).(principal)
	return p.service
}

// dataScope é o tenant efetivo de uma chamada de dados. Para o servidor
// (service key), o tenant vem de X-Tenant-ID; "*" libera acesso cross-tenant
// (equivalente ao service_role do Supabase, e igualmente restrito ao backend).
type dataScope struct {
	tenant  db.Tenant
	all     bool
	userID  string
	service bool
}

func (s *Server) scope(w http.ResponseWriter, r *http.Request) (dataScope, bool) {
	if c := claims(r); c != nil {
		return dataScope{
			tenant: db.Tenant{ID: c.TenantID, UserID: c.Subject, Role: c.Role},
			userID: c.Subject,
		}, true
	}
	hdr := strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
	if hdr == "" {
		httpx.Error(w, http.StatusBadRequest, "missing_tenant",
			"X-Tenant-ID é obrigatório para chamadas de serviço")
		return dataScope{}, false
	}
	uid := strings.TrimSpace(r.Header.Get("X-User-ID"))
	if hdr == "*" {
		return dataScope{all: true, userID: uid, service: true}, true
	}
	return dataScope{
		tenant:  db.Tenant{ID: hdr, UserID: uid, Role: "service"},
		userID:  uid,
		service: true,
	}, true
}

func (s *Server) withScope(ctx context.Context, sc dataScope, fn func(pgx.Tx) error) error {
	if sc.all {
		return s.DB.WithServiceTx(ctx, fn)
	}
	return s.DB.WithTenantTx(ctx, sc.tenant, fn)
}

// requireUser bloqueia endpoints exclusivos de usuário (ex.: senha).
func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) bool {
	if claims(r) == nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request",
			"endpoint de usuário; use a rota apropriada para o servidor")
		return false
	}
	return true
}
