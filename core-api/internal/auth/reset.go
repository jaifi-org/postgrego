package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"

	"github.com/jackc/pgx/v5"
)

var ErrResetInvalid = errors.New("link de recuperação inválido ou expirado")

// CreatePasswordReset gera um token de uso único para o e-mail. Se o e-mail não
// existir, devolve vazio sem erro (a API responde igual, anti-enumeração).
func (s *Service) CreatePasswordReset(ctx context.Context, email string) (userID, name, token string, err error) {
	err = s.db.Svc.QueryRow(ctx, `
		select id::text, coalesce(name, '') from core.users
		 where lower(email) = lower($1) and disabled_at is null`, email).Scan(&userID, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", err
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", "", err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])

	if _, err := s.db.Svc.Exec(ctx, `
		delete from core.password_resets where user_id = $1::uuid and used_at is null`, userID); err != nil {
		return "", "", "", err
	}
	if _, err := s.db.Svc.Exec(ctx, `
		insert into core.password_resets (user_id, token_hash, expires_at)
		values ($1::uuid, $2, now() + interval '1 hour')`, userID, hash); err != nil {
		return "", "", "", err
	}
	return userID, name, token, nil
}

// ResetPasswordWithToken troca a senha e invalida todas as sessões do usuário.
func (s *Service) ResetPasswordWithToken(ctx context.Context, token, next string) error {
	if len(next) < 8 {
		return errors.New("a senha precisa ter pelo menos 8 caracteres")
	}
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])

	var id, userID string
	err := s.db.Svc.QueryRow(ctx, `
		select id::text, user_id::text from core.password_resets
		 where token_hash = $1 and used_at is null and expires_at > now()`, hash).Scan(&id, &userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrResetInvalid
	}
	if err != nil {
		return err
	}

	release, err := s.acquireHash(ctx)
	if err != nil {
		return err
	}
	defer release()
	newHash, err := HashPassword(next)
	if err != nil {
		return err
	}
	tx, err := s.db.Svc.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `update core.users set password_hash = $2 where id = $1::uuid`, userID, newHash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update core.password_resets set used_at = now() where id = $1::bigint`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `delete from core.refresh_tokens where user_id = $1::uuid`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
