package auth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ErrOAuthUserNotFound é devolvido quando o e-mail do provedor não corresponde a
// nenhum usuário do CRM. Cadastro público continua desabilitado: o admin cria o
// usuário e o primeiro login social vincula a identidade.
var ErrOAuthUserNotFound = errors.New("conta não encontrada para este e-mail")

// ErrOAuthLinkUnverified evita pre-hijacking: não vincula identidade Google a
// uma conta local cujo e-mail nunca foi verificado.
var ErrOAuthLinkUnverified = errors.New("conta existente com e-mail não verificado")

// LoginOAuth autentica por identidade externa (Google). Ordem:
//  1. identidade já vinculada (provider + sub);
//  2. usuário existente com o mesmo e-mail (vincula a identidade);
//  3. erro: conta não encontrada.
func (s *Service) LoginOAuth(ctx context.Context, provider, providerID, email string, emailVerified bool, name, avatar string) (*Session, error) {
	var userID string
	err := s.db.Svc.QueryRow(ctx, `
		select user_id::text from core.user_identities
		 where provider = $1 and provider_user_id = $2`, provider, providerID).Scan(&userID)

	if errors.Is(err, pgx.ErrNoRows) {
		if email == "" {
			return nil, ErrOAuthUserNotFound
		}
		var accountVerified bool
		err = s.db.Svc.QueryRow(ctx, `
			select id::text, email_verified
			  from core.users where lower(email) = lower($1)`, email).Scan(&userID, &accountVerified)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOAuthUserNotFound
		}
		if err != nil {
			return nil, err
		}
		if !accountVerified {
			return nil, ErrOAuthLinkUnverified
		}
		if _, err := s.db.Svc.Exec(ctx, `
			insert into core.user_identities (user_id, provider, provider_user_id, email)
			values ($1::uuid, $2, $3, $4)
			on conflict (provider, provider_user_id)
			do update set email = excluded.email`, userID, provider, providerID, email); err != nil {
			return nil, err
		}
		if emailVerified {
			_, _ = s.db.Svc.Exec(ctx, `
				update core.users set email_verified = true
				 where id = $1::uuid and not email_verified`, userID)
		}
	} else if err != nil {
		return nil, err
	}

	var (
		u        User
		disabled bool
	)
	if err := s.db.Svc.QueryRow(ctx, `
		select id::text, email::text, coalesce(name,''), coalesce(avatar_url,''),
		       email_verified, disabled_at is not null
		  from core.users where id = $1::uuid`, userID).
		Scan(&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.EmailVerified, &disabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrOAuthUserNotFound
		}
		return nil, err
	}
	if disabled {
		return nil, ErrDisabled
	}
	// Completa o perfil com o que o provedor trouxe, sem sobrescrever o que o
	// escritório já cadastrou.
	if u.Name == "" && name != "" {
		u.Name = name
		_, _ = s.db.Svc.Exec(ctx, `update core.users set name = $2 where id = $1::uuid and coalesce(name,'') = ''`, u.ID, name)
	}
	if u.AvatarURL == "" && avatar != "" {
		u.AvatarURL = avatar
		_, _ = s.db.Svc.Exec(ctx, `update core.users set avatar_url = $2 where id = $1::uuid and coalesce(avatar_url,'') = ''`, u.ID, avatar)
	}

	members, err := s.memberships(ctx, s.db.Svc, u.ID)
	if err != nil {
		return nil, err
	}
	tenant, err := pickTenant(members, "")
	if err != nil {
		return nil, err
	}
	sess, err := s.newSession(ctx, u, tenant, "")
	if err != nil {
		return nil, err
	}
	sess.Memberships = members
	_, _ = s.db.Svc.Exec(ctx, `update core.users set last_sign_in_at = now() where id = $1::uuid`, u.ID)
	return sess, nil
}
