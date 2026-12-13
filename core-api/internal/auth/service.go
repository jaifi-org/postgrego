package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/postgrego/postgrego/core-api/internal/db"
)

var (
	ErrInvalidCredentials = errors.New("credenciais inválidas")
	ErrInvalidToken       = errors.New("sessão inválida")
	ErrDisabled           = errors.New("conta desabilitada")
	ErrTenantInactive     = errors.New("escritório inativo")
	ErrForbidden          = errors.New("acesso negado")
	ErrWrongPassword      = errors.New("senha atual incorreta")
	ErrHashBusy           = errors.New("hash de senha ocupado")
)

const refreshTTL = 30 * 24 * time.Hour

type User struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	Name          string `json:"name"`
	AvatarURL     string `json:"avatar_url,omitempty"`
	EmailVerified bool   `json:"email_verified"`
}

type TenantInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type Membership struct {
	TenantID   string `json:"tenant_id"`
	TenantName string `json:"tenant_name"`
	Role       string `json:"role"`
}

type Session struct {
	AccessToken  string       `json:"access_token"`
	RefreshToken string       `json:"refresh_token"`
	ExpiresIn    int          `json:"expires_in"`
	User         User         `json:"user"`
	Tenant       TenantInfo   `json:"tenant"`
	Memberships  []Membership `json:"memberships"`
}

type Service struct {
	db          *db.DB
	jwt         *Manager
	hashSem     chan struct{}
	hashTimeout time.Duration
}

type Option func(*Service)

func WithHashConcurrency(n int) Option {
	return func(s *Service) {
		if n > 0 {
			s.hashSem = make(chan struct{}, n)
		}
	}
}

func WithHashQueueTimeout(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.hashTimeout = d
		}
	}
}

func NewService(database *db.DB, jwt *Manager, opts ...Option) *Service {
	s := &Service{db: database, jwt: jwt, hashTimeout: 2 * time.Second}
	for _, o := range opts {
		o(s)
	}
	if s.hashSem == nil {
		s.hashSem = make(chan struct{}, 2)
	}
	return s
}

// acquireHash limita hashes argon2 simultâneos (19 MiB cada) e devolve 503
// quando a fila estoura o timeout, em vez de derrubar o container.
func (s *Service) acquireHash(ctx context.Context) (func(), error) {
	if s.hashSem == nil {
		return func() {}, nil
	}
	timer := time.NewTimer(s.hashTimeout)
	defer timer.Stop()
	select {
	case s.hashSem <- struct{}{}:
		return func() { <-s.hashSem }, nil
	case <-timer.C:
		return nil, ErrHashBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) Login(ctx context.Context, email, password, requestedTenant string) (*Session, error) {
	release, err := s.acquireHash(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	var (
		u        User
		hash     *string
		disabled bool
	)
	err = s.db.Svc.QueryRow(ctx, `
		select id::text, email::text, coalesce(name,''), coalesce(avatar_url,''),
		       email_verified, password_hash, disabled_at is not null
		  from core.users where email = $1`, email).
		Scan(&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.EmailVerified, &hash, &disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		VerifyDummy(password)
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if hash == nil || *hash == "" {
		VerifyDummy(password)
		return nil, ErrInvalidCredentials
	}
	ok, needsRehash := VerifyPassword(password, *hash)
	if !ok {
		return nil, ErrInvalidCredentials
	}
	if disabled {
		return nil, ErrDisabled
	}
	if needsRehash {
		if newHash, err := HashPassword(password); err == nil {
			// CAS: só troca se ninguém mudou o hash entre a leitura e agora.
			_, _ = s.db.Svc.Exec(ctx,
				`update core.users set password_hash=$1 where id=$2 and password_hash=$3`,
				newHash, u.ID, *hash)
		}
	}

	members, err := s.memberships(ctx, s.db.Svc, u.ID)
	if err != nil {
		return nil, err
	}
	tenant, err := pickTenant(members, requestedTenant)
	if err != nil {
		return nil, err
	}

	sess, err := s.newSession(ctx, u, tenant, "")
	if err != nil {
		return nil, err
	}
	sess.Memberships = members
	_, _ = s.db.Svc.Exec(ctx, `update core.users set last_sign_in_at=now() where id=$1`, u.ID)
	return sess, nil
}

func (s *Service) Refresh(ctx context.Context, raw string) (*Session, error) {
	hash := HashToken(raw)

	var (
		id, userID, familyID, tenantID string
		usedAt, revokedAt              *time.Time
		expiresAt                      time.Time
	)
	err := s.db.Svc.QueryRow(ctx, `
		select id::text, user_id::text, family_id::text,
		       coalesce(tenant_id::text,''), used_at, revoked_at, expires_at
		  from core.refresh_tokens where token_hash=$1`, hash).
		Scan(&id, &userID, &familyID, &tenantID, &usedAt, &revokedAt, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if revokedAt != nil || time.Now().After(expiresAt) {
		return nil, ErrInvalidToken
	}
	if usedAt != nil {
		// Reuso: dentro da tolerância é concorrência de abas; fora, revoga a família.
		if time.Since(*usedAt) > 10*time.Second {
			_ = s.revokeFamily(ctx, familyID)
			return nil, ErrInvalidToken
		}
	} else {
		if _, err := s.db.Svc.Exec(ctx,
			`update core.refresh_tokens set used_at=now() where id=$1 and used_at is null`, id); err != nil {
			return nil, err
		}
	}

	var u User
	var disabled bool
	err = s.db.Svc.QueryRow(ctx, `
		select id::text, email::text, coalesce(name,''), coalesce(avatar_url,''),
		       email_verified, disabled_at is not null
		  from core.users where id=$1`, userID).
		Scan(&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.EmailVerified, &disabled)
	if err != nil {
		return nil, ErrInvalidToken
	}
	if disabled {
		return nil, ErrDisabled
	}

	members, err := s.memberships(ctx, s.db.Svc, userID)
	if err != nil {
		return nil, err
	}
	tenant, err := pickTenant(members, tenantID)
	if err != nil {
		return nil, err
	}
	sess, err := s.newSession(ctx, u, tenant, familyID)
	if err != nil {
		return nil, err
	}
	sess.Memberships = members
	return sess, nil
}

func (s *Service) Logout(ctx context.Context, raw string) error {
	var familyID string
	err := s.db.Svc.QueryRow(ctx,
		`select family_id::text from core.refresh_tokens where token_hash=$1`, HashToken(raw)).
		Scan(&familyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.revokeFamily(ctx, familyID)
}

func (s *Service) Me(ctx context.Context, userID string) (*Session, error) {
	var u User
	var disabled bool
	err := s.db.Svc.QueryRow(ctx, `
		select id::text, email::text, coalesce(name,''), coalesce(avatar_url,''),
		       email_verified, disabled_at is not null
		  from core.users where id=$1`, userID).
		Scan(&u.ID, &u.Email, &u.Name, &u.AvatarURL, &u.EmailVerified, &disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if disabled {
		return nil, ErrDisabled
	}
	members, err := s.memberships(ctx, s.db.Svc, userID)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, ErrForbidden
	}
	return &Session{User: u, Tenant: TenantInfo{ID: members[0].TenantID, Name: members[0].TenantName, Role: members[0].Role}, Memberships: members}, nil
}

func (s *Service) ChangePassword(ctx context.Context, userID, current, next string) error {
	if len(next) < 8 {
		return fmt.Errorf("nova senha muito curta")
	}
	release, err := s.acquireHash(ctx)
	if err != nil {
		return err
	}
	defer release()
	var hash *string
	err = s.db.Svc.QueryRow(ctx, `select password_hash from core.users where id=$1`, userID).Scan(&hash)
	if err != nil {
		return err
	}
	if hash == nil || *hash == "" {
		return ErrWrongPassword
	}
	if ok, _ := VerifyPassword(current, *hash); !ok {
		return ErrWrongPassword
	}
	newHash, err := HashPassword(next)
	if err != nil {
		return err
	}
	// Troca de senha e revogação das sessões na mesma transação: se o CAS
	// perder (outra troca concorrente), nada é revogado; se vencer, não sobra
	// refresh token válido do segredo antigo.
	tx, err := s.db.Svc.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`update core.users set password_hash=$1 where id=$2 and password_hash=$3`,
		newHash, userID, *hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrWrongPassword
	}
	if _, err := tx.Exec(ctx, `delete from core.refresh_tokens where user_id=$1`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SessionActive valida, a cada requisição autenticada, que a sessão ainda vale:
// o usuário existe e não está desabilitado, o escritório está ativo e o vínculo
// continua existindo com o papel alegado no token (quando informado). É a
// barreira que impede um access token de 15 minutos sobreviver a ban/expulsão.
func (s *Service) SessionActive(ctx context.Context, userID, tenantID string, role ...string) error {
	var (
		disabled bool
		status   string
		member   string
	)
	err := s.db.Svc.QueryRow(ctx, `
		select u.disabled_at is not null, t.status, coalesce(tm.role::text, '')
		  from core.users u
		  join core.tenants t on t.id = $2::uuid
		  left join core.tenant_members tm
		         on tm.tenant_id = t.id and tm.user_id = u.id
		 where u.id = $1::uuid`, userID, tenantID).
		Scan(&disabled, &status, &member)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidToken
	}
	if err != nil {
		return err
	}
	if disabled {
		return ErrDisabled
	}
	if status != "active" {
		return ErrTenantInactive
	}
	if member == "" {
		return ErrInvalidToken
	}
	if len(role) > 0 && role[0] != "" && member != role[0] {
		return ErrInvalidToken
	}
	return nil
}

func (s *Service) newSession(ctx context.Context, u User, t TenantInfo, familyID string) (*Session, error) {
	raw, hash, err := NewRefreshToken()
	if err != nil {
		return nil, err
	}
	var fam string
	err = s.db.Svc.QueryRow(ctx, `
		insert into core.refresh_tokens (user_id, family_id, tenant_id, token_hash, expires_at)
		values ($1, coalesce(nullif($2,'')::uuid, gen_random_uuid()), $3, $4, now() + $5::interval)
		returning family_id::text`,
		u.ID, familyID, t.ID, hash, fmt.Sprintf("%d seconds", int(refreshTTL.Seconds()))).Scan(&fam)
	if err != nil {
		return nil, err
	}
	access, exp, err := s.jwt.Issue(u.ID, t.ID, t.Role)
	if err != nil {
		return nil, err
	}
	return &Session{
		AccessToken:  access,
		RefreshToken: raw,
		ExpiresIn:    int(time.Until(exp).Seconds()),
		User:         u,
		Tenant:       t,
	}, nil
}

func (s *Service) revokeFamily(ctx context.Context, familyID string) error {
	_, err := s.db.Svc.Exec(ctx,
		`update core.refresh_tokens set revoked_at=now() where family_id=$1 and revoked_at is null`,
		familyID)
	return err
}

func (s *Service) memberships(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, userID string) ([]Membership, error) {
	rows, err := q.Query(ctx, `
		select tm.tenant_id::text, t.name, tm.role::text
		  from core.tenant_members tm
		  join core.tenants t on t.id = tm.tenant_id
		 where tm.user_id = $1
		 order by case tm.role when 'owner' then 0 when 'admin' then 1 else 2 end,
		          tm.created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.TenantID, &m.TenantName, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func pickTenant(members []Membership, requested string) (TenantInfo, error) {
	if len(members) == 0 {
		return TenantInfo{}, ErrForbidden
	}
	if requested != "" {
		for _, m := range members {
			if m.TenantID == requested {
				return TenantInfo{ID: m.TenantID, Name: m.TenantName, Role: m.Role}, nil
			}
		}
		return TenantInfo{}, ErrForbidden
	}
	m := members[0]
	return TenantInfo{ID: m.TenantID, Name: m.TenantName, Role: m.Role}, nil
}
