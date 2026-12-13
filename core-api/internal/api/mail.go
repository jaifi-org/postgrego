package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/postgrego/postgrego/core-api/internal/auth"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
)

// POST /auth/forgot — sempre responde neutro (não revela se o e-mail existe).
func (s *Server) forgotPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := httpx.Decode(w, r, &req, 4<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "corpo inválido")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" || !strings.Contains(email, "@") {
		httpx.JSON(w, http.StatusAccepted, map[string]bool{"ok": true})
		return
	}
	if s.ResetLimiter != nil {
		ip := httpx.ClientIPWithTrusted(r, s.TrustedProxies)
		// Bounded e por IP: o mapa em memória antigo crescia por e-mail e não
		// tinha teto. A reserva fica de pé mesmo quando o e-mail não existe,
		// para não virar oráculo de enumeração.
		if retry, ok := s.ResetLimiter.Reserve(email, ip); !ok {
			if retry > 0 {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retry/time.Second)+1))
			}
			httpx.JSON(w, http.StatusAccepted, map[string]bool{"ok": true})
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	_, name, token, err := s.Auth.CreatePasswordReset(ctx, email)
	if err != nil {
		s.Log.Error("forgot: criar token", "err", err)
		httpx.JSON(w, http.StatusAccepted, map[string]bool{"ok": true})
		return
	}
	if token != "" && s.Mail != nil && s.Mail.Configured() {
		link := strings.TrimRight(s.AppURL, "/") + "/redefinir-senha?token=" + url.QueryEscape(token)
		hello := strings.TrimSpace(name)
		if hello == "" {
			hello = "olá"
		}
		text := fmt.Sprintf("%s,\n\nRecebemos um pedido para redefinir sua senha no Postgrego.\n\nAbra o link (válido por 1 hora):\n%s\n\nSe não foi você, ignore este e-mail.\n", hello, link)
		htmlBody := fmt.Sprintf(`<p>%s,</p><p>Recebemos um pedido para redefinir sua senha no <strong>Postgrego</strong>.</p><p><a href="%s">Criar nova senha</a> (válido por 1 hora)</p><p>Se não foi você, ignore este e-mail.</p>`, htmlEscape(hello), link)
		if err := s.Mail.Send(ctx, email, "Redefinir sua senha — Postgrego", text, htmlBody); err != nil {
			s.Log.Error("forgot: enviar e-mail", "to", email, "err", err)
		} else {
			s.Log.Info("forgot: e-mail enviado", "to", email)
		}
	} else if token != "" {
		s.Log.Warn("forgot: SMTP não configurado; e-mail não enviado", "to", email)
	}
	httpx.JSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

type resetReq struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// POST /auth/reset — troca a senha pelo token do e-mail.
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) {
	var req resetReq
	if err := httpx.Decode(w, r, &req, 8<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "corpo inválido")
		return
	}
	if strings.TrimSpace(req.Token) == "" || len(req.Password) < 8 {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "token obrigatório e senha com 8+ caracteres")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.Auth.ResetPasswordWithToken(ctx, req.Token, req.Password); err != nil {
		if errors.Is(err, auth.ErrResetInvalid) {
			httpx.Error(w, http.StatusBadRequest, "reset_invalid", "link inválido ou expirado")
			return
		}
		s.Log.Error("reset: trocar senha", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "não foi possível redefinir")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}
