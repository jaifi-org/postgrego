package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/postgrego/postgrego/core-api/internal/auth"
)

// /auth/forgot usa o limiter por e-mail+IP e responde neutro quando o limite
// estoura, sem revelar se o e-mail existe.
func TestForgotPasswordRateLimited(t *testing.T) {
	limiter := auth.NewLoginLimiter(1, 10, 15*time.Minute)
	srv := &Server{Log: slog.Default(), ResetLimiter: limiter}

	// Consome a única reserva do par e-mail+IP.
	if _, ok := limiter.Reserve("vitima@example.com", "203.0.113.7"); !ok {
		t.Fatal("primeira reserva deveria passar")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/forgot",
		strings.NewReader(`{"email":"vitima@example.com"}`))
	req.RemoteAddr = "203.0.113.7:1234"
	srv.forgotPassword(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Fatal("esperava Retry-After no bloqueio")
	}
	if body := rec.Body.String(); !strings.Contains(body, "ok") {
		t.Fatalf("corpo inesperado: %s", body)
	}
}
