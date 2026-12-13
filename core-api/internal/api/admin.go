package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/postgrego/postgrego/core-api/internal/auth"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
)

// Endpoints administrativos de identidade, equivalentes ao subconjunto de
// auth.admin.* que o backend do produto usa. Só aceitam a service key.

type adminUser struct {
	ID            string            `json:"id"`
	Email         string            `json:"email"`
	Name          string            `json:"name,omitempty"`
	EmailVerified bool              `json:"email_verified"`
	Disabled      bool              `json:"disabled"`
	BannedUntil   *time.Time        `json:"banned_until"`
	LastSignInAt  *time.Time        `json:"last_sign_in_at"`
	CreatedAt     time.Time         `json:"created_at"`
	UserMetadata  map[string]string `json:"user_metadata"`
}

func (s *Server) serviceMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isService(r) {
			httpx.Error(w, http.StatusForbidden, "forbidden", "requer service key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) adminRoutes(mux *http.ServeMux) {
	mux.Handle("GET /admin/users", s.authMW(s.serviceMW(http.HandlerFunc(s.adminListUsers))))
	mux.Handle("POST /admin/users", s.authMW(s.serviceMW(http.HandlerFunc(s.adminCreateUser))))
	mux.Handle("GET /admin/users/{id}", s.authMW(s.serviceMW(http.HandlerFunc(s.adminGetUser))))
	mux.Handle("PATCH /admin/users/{id}", s.authMW(s.serviceMW(http.HandlerFunc(s.adminPatchUser))))
	mux.Handle("DELETE /admin/users/{id}", s.authMW(s.serviceMW(http.HandlerFunc(s.adminDeleteUser))))
	// Listagem escopada por tenant: usa o mesmo filtro de vínculo de
	// GET /admin/users?tenant_id=... e inclui o papel da membership.
	mux.Handle("GET /admin/tenants/{id}/users", s.authMW(s.serviceMW(http.HandlerFunc(s.adminTenantUsers))))
}

// adminUsersQuery devolve a consulta de listagem paginada e a de contagem.
// Sem tenant mantém a listagem global (uso de plataforma). Com tenant, as duas
// consultas filtram pelo vínculo em core.tenant_members — a contagem precisa do
// mesmo filtro para o total bater com a página. A listagem filtrada traz
// também o papel, usado por GET /admin/tenants/{id}/users.
func adminUsersQuery(tenantID string) (list, count string) {
	const cols = `u.id::text, u.email::text, coalesce(u.name,''), u.email_verified,
		       u.disabled_at, u.last_sign_in_at, u.created_at`
	if tenantID == "" {
		return `select ` + cols + `
		  from core.users u
		 order by u.created_at desc
		 limit $1 offset $2`,
			`select count(*) from core.users`
	}
	return `select ` + cols + `, m.role::text
		  from core.users u
		  join core.tenant_members m
		    on m.user_id = u.id and m.tenant_id = $1
		 order by u.created_at desc
		 limit $2 offset $3`,
		`select count(*)
		   from core.users u
		   join core.tenant_members m
		     on m.user_id = u.id and m.tenant_id = $1`
}

// adminPageParams mantém a paginação histórica (page/perPage, máx. 1000).
func adminPageParams(r *http.Request) (page, perPage int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	perPage, _ = strconv.Atoi(r.URL.Query().Get("perPage"))
	if page < 1 {
		page = 1
	}
	if perPage < 1 || perPage > 1000 {
		perPage = 50
	}
	return page, perPage
}

// adminTenantUser é o usuário com o papel que ele tem no tenant consultado.
type adminTenantUser struct {
	adminUser
	Role string `json:"role"`
}

// scanAdminUser lê as colunas comuns de adminUser; role só é passado quando a
// consulta inclui m.role.
func scanAdminUser(rows pgx.Rows, u *adminUser, role *string) error {
	dest := []any{&u.ID, &u.Email, &u.Name, &u.EmailVerified,
		&u.BannedUntil, &u.LastSignInAt, &u.CreatedAt}
	if role != nil {
		dest = append(dest, role)
	}
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	u.Disabled = u.BannedUntil != nil
	u.UserMetadata = map[string]string{"name": u.Name}
	return nil
}

// adminUsersPage lista uma página de usuários e o total com o mesmo filtro.
// tenantID vazio lista todos (plataforma); preenchido, só os membros do tenant
// e com o papel preenchido.
func (s *Server) adminUsersPage(ctx context.Context, tenantID string, page, perPage int) ([]adminTenantUser, int64, error) {
	listSQL, countSQL := adminUsersQuery(tenantID)
	offset := (page - 1) * perPage

	var (
		rows pgx.Rows
		err  error
	)
	if tenantID == "" {
		rows, err = s.DB.Svc.Query(ctx, listSQL, perPage, offset)
	} else {
		rows, err = s.DB.Svc.Query(ctx, listSQL, tenantID, perPage, offset)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	users := make([]adminTenantUser, 0, perPage)
	for rows.Next() {
		var tu adminTenantUser
		var role *string
		if tenantID != "" {
			role = &tu.Role
		}
		if err := scanAdminUser(rows, &tu.adminUser, role); err != nil {
			return nil, 0, err
		}
		users = append(users, tu)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	var total int64
	if tenantID == "" {
		err = s.DB.Svc.QueryRow(ctx, countSQL).Scan(&total)
	} else {
		err = s.DB.Svc.QueryRow(ctx, countSQL, tenantID).Scan(&total)
	}
	if err != nil {
		return nil, 0, err
	}
	return users, total, nil
}

func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	page, perPage := adminPageParams(r)
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	if tenantID != "" && !isUUID(tenantID) {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "tenant_id inválido")
		return
	}

	listed, total, err := s.adminUsersPage(r.Context(), tenantID, page, perPage)
	if err != nil {
		s.dbError(w, err)
		return
	}
	// A variante global mantém o shape histórico: sem o campo role.
	users := make([]adminUser, 0, len(listed))
	for _, tu := range listed {
		users = append(users, tu.adminUser)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"users": users, "total": total})
}

func (s *Server) adminTenantUsers(w http.ResponseWriter, r *http.Request) {
	tenantID := strings.TrimSpace(r.PathValue("id"))
	if !isUUID(tenantID) {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "tenant_id inválido")
		return
	}
	page, perPage := adminPageParams(r)

	users, total, err := s.adminUsersPage(r.Context(), tenantID, page, perPage)
	if err != nil {
		s.dbError(w, err)
		return
	}
	// Leitura escopada é registrada (best-effort) para rastrear acesso
	// cross-tenant pela service key.
	s.adminAudit(r.Context(), r, "admin.tenant.users.list", "tenant", tenantID,
		map[string]any{
			"tenant_id": tenantID,
			"page":      page,
			"per_page":  perPage,
			"total":     total,
		})
	httpx.JSON(w, http.StatusOK, map[string]any{"users": users, "total": total})
}

func (s *Server) adminGetUser(w http.ResponseWriter, r *http.Request) {
	u, err := s.loadUser(r.Context(), r.PathValue("id"))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "usuário não encontrado")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": u})
}

type createUserReq struct {
	Email        string            `json:"email"`
	Password     string            `json:"password"`
	EmailConfirm bool              `json:"email_confirm"`
	Name         string            `json:"name,omitempty"`
	UserMetadata map[string]string `json:"user_metadata,omitempty"`
	TenantID     string            `json:"tenant_id,omitempty"`
	Role         string            `json:"role,omitempty"`
	CreateTenant bool              `json:"create_tenant,omitempty"`
	Plan         string            `json:"plan,omitempty"`
}

func (s *Server) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserReq
	if err := httpx.Decode(w, r, &req, 64<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if req.Email == "" || !strings.Contains(req.Email, "@") {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "email inválido")
		return
	}
	if req.Password != "" && len(req.Password) < 8 {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "senha precisa de ao menos 8 caracteres")
		return
	}
	if req.Role == "" {
		req.Role = "member"
	}
	if req.Role != "owner" && req.Role != "admin" && req.Role != "member" {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "role inválido")
		return
	}
	name := req.Name
	if name == "" {
		name = req.UserMetadata["name"]
	}

	var hash *string
	if req.Password != "" {
		h, err := auth.HashPassword(req.Password)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "internal", "erro ao gerar hash")
			return
		}
		hash = &h
	}

	var u adminUser
	err := s.DB.WithServiceTx(r.Context(), func(tx pgx.Tx) error {
		err := tx.QueryRow(r.Context(), `
			insert into core.users (email, password_hash, email_verified, name)
			values ($1, $2, $3, nullif($4,''))
			returning id::text, email::text, coalesce(name,''), email_verified,
			          disabled_at, last_sign_in_at, created_at`,
			req.Email, hash, req.EmailConfirm, name).
			Scan(&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.BannedUntil, &u.LastSignInAt, &u.CreatedAt)
		if err != nil {
			return err
		}
		if req.CreateTenant {
			if err := createTenantFor(r.Context(), tx, u.ID, nameOr(name, req.Email), req.Plan); err != nil {
				return err
			}
			return nil
		}
		if req.TenantID != "" {
			_, err := tx.Exec(r.Context(), `
				insert into core.tenant_members (tenant_id, user_id, role)
				values ($1, $2, $3)
				on conflict (tenant_id, user_id) do update set role = excluded.role`,
				req.TenantID, u.ID, req.Role)
			return err
		}
		return nil
	})
	if err != nil {
		if isUniqueViolation(err) {
			// Mensagem compatível com o regex /already|registered|exists/ do app.
			httpx.Error(w, http.StatusConflict, "email_exists", "email already registered")
			return
		}
		s.dbError(w, err)
		return
	}
	u.Disabled = u.BannedUntil != nil
	u.UserMetadata = map[string]string{"name": u.Name}
	meta := map[string]any{"email": u.Email, "created_tenant": req.CreateTenant}
	if req.CreateTenant {
		// O tenant criado tem o mesmo id do usuário dono.
		meta["tenant_id"] = u.ID
	} else if isUUID(req.TenantID) {
		meta["tenant_id"] = req.TenantID
		meta["role"] = req.Role
	}
	s.adminAudit(r.Context(), r, "admin.user.create", "user", u.ID, meta)
	httpx.JSON(w, http.StatusCreated, map[string]any{"user": u})
}

func createTenantFor(ctx context.Context, tx pgx.Tx, id, name, plan string) error {
	if plan == "" {
		plan = "essencial"
	}
	_, err := tx.Exec(ctx, `
		insert into core.tenants (id, slug, name, plan)
		values ($1, $2, $3, $4)
		on conflict (id) do nothing`, id, slugFor(name), name, plan)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		insert into core.tenant_members (tenant_id, user_id, role)
		values ($1, $1, 'owner')
		on conflict (tenant_id, user_id) do update set role = 'owner'`, id)
	return err
}

var slugClean = regexp.MustCompile(`[^a-z0-9]+`)

func slugFor(name string) string {
	base := slugClean.ReplaceAllString(strings.ToLower(name), "-")
	base = strings.Trim(base, "-")
	if len(base) > 24 {
		base = base[:24]
	}
	if base == "" {
		base = "tenant"
	}
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return base + "-" + hex.EncodeToString(b)
}

func nameOr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

type patchUserReq struct {
	Email        *string            `json:"email,omitempty"`
	Password     *string            `json:"password,omitempty"`
	Name         *string            `json:"name,omitempty"`
	UserMetadata *map[string]string `json:"user_metadata,omitempty"`
	BanDuration  *string            `json:"ban_duration,omitempty"`
}

func (s *Server) adminPatchUser(w http.ResponseWriter, r *http.Request) {
	var req patchUserReq
	if err := httpx.Decode(w, r, &req, 64<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	sets := []string{}
	args := []any{}
	add := func(expr string, v any) {
		args = append(args, v)
		sets = append(sets, expr+" = $"+strconv.Itoa(len(args)))
	}
	if req.Email != nil {
		email := strings.TrimSpace(strings.ToLower(*req.Email))
		if !strings.Contains(email, "@") {
			httpx.Error(w, http.StatusBadRequest, "bad_request", "email inválido")
			return
		}
		add("email", email)
	}
	if req.Password != nil {
		if len(*req.Password) < 8 {
			httpx.Error(w, http.StatusBadRequest, "bad_request", "senha precisa de ao menos 8 caracteres")
			return
		}
		h, err := auth.HashPassword(*req.Password)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "internal", "erro ao gerar hash")
			return
		}
		add("password_hash", h)
	}
	if req.Name != nil {
		add("name", strings.TrimSpace(*req.Name))
	} else if req.UserMetadata != nil {
		if v, ok := (*req.UserMetadata)["name"]; ok {
			add("name", strings.TrimSpace(v))
		}
	}
	if req.BanDuration != nil {
		if strings.EqualFold(*req.BanDuration, "none") || *req.BanDuration == "" {
			sets = append(sets, "disabled_at = null")
		} else {
			sets = append(sets, "disabled_at = now()")
		}
	}
	if len(sets) == 0 {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "nada para atualizar")
		return
	}
	id := r.PathValue("id")
	// Senha nova e banimento encerram sessões: apaga os refresh tokens na mesma
	// transação da atualização.
	revoke := req.Password != nil
	if req.BanDuration != nil && !banNone(*req.BanDuration) {
		revoke = true
	}
	args = append(args, id)
	var u adminUser
	err := s.DB.WithServiceTx(r.Context(), func(tx pgx.Tx) error {
		err := tx.QueryRow(r.Context(), `
			update core.users set `+strings.Join(sets, ", ")+`
			 where id = $`+strconv.Itoa(len(args))+`
			returning id::text, email::text, coalesce(name,''), email_verified,
			          disabled_at, last_sign_in_at, created_at`, args...).
			Scan(&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.BannedUntil, &u.LastSignInAt, &u.CreatedAt)
		if err != nil {
			return err
		}
		if revoke {
			if _, err := tx.Exec(r.Context(),
				`delete from core.refresh_tokens where user_id=$1`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "usuário não encontrado")
		return
	}
	if err != nil {
		if isUniqueViolation(err) {
			httpx.Error(w, http.StatusConflict, "email_exists", "email already registered")
			return
		}
		s.dbError(w, err)
		return
	}
	// Desbanir também precisa limpar o cache: o usuário pode estar com um
	// "desabilitado" memorizado por até 10s.
	s.InvalidateSession(id)
	u.Disabled = u.BannedUntil != nil
	u.UserMetadata = map[string]string{"name": u.Name}
	meta := map[string]any{"email": u.Email}
	if req.Email != nil {
		meta["email_changed"] = true
	}
	if req.Password != nil {
		meta["password_changed"] = true
	}
	if req.BanDuration != nil {
		meta["banned"] = !banNone(*req.BanDuration)
		meta["ban_duration"] = *req.BanDuration
	}
	s.adminAudit(r.Context(), r, "admin.user.update", "user", id, meta)
	httpx.JSON(w, http.StatusOK, map[string]any{"user": u})
}

func banNone(v string) bool {
	return v == "" || strings.EqualFold(v, "none")
}

func (s *Server) adminDeleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Resolve o tenant antes da exclusão: o vínculo cai junto (CASCADE) e a
	// auditoria precisa do tenant.
	auditTenant := s.adminUserTenant(r.Context(), id)
	err := s.DB.WithServiceTx(r.Context(), func(tx pgx.Tx) error {
		// Dono de tenant não é apagado: desative (disabled_at) para preservar
		// o escritório e o histórico.
		var owns bool
		if err := tx.QueryRow(r.Context(), `
			select exists (select 1 from core.tenant_members where user_id=$1 and role='owner')`,
			id).Scan(&owns); err != nil {
			return err
		}
		if owns {
			return errOwnsTenant
		}
		// FKs NO ACTION em autoria: preserva o registro, remove a referência.
		if _, err := tx.Exec(r.Context(), `update core.files set created_by=null where created_by=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `update core.api_keys set created_by=null where created_by=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `update core.api_keys set service_user_id=null where service_user_id=$1`, id); err != nil {
			return err
		}
		tag, err := tx.Exec(r.Context(), `delete from core.users where id=$1`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
	switch {
	case errors.Is(err, errOwnsTenant):
		httpx.Error(w, http.StatusConflict, "owns_tenant",
			"usuário é dono de um escritório; desative em vez de apagar")
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "not_found", "usuário não encontrado")
	case err != nil:
		s.dbError(w, err)
	default:
		// Refresh tokens caem junto pelo ON DELETE CASCADE; o cache de sessão
		// deste processo precisa ser limpo à mão.
		s.InvalidateSession(id)
		meta := map[string]any{}
		if auditTenant != "" {
			meta["tenant_id"] = auditTenant
		}
		s.adminAudit(r.Context(), r, "admin.user.delete", "user", id, meta)
		w.WriteHeader(http.StatusNoContent)
	}
}

var errOwnsTenant = errors.New("usuário é dono de tenant")

func (s *Server) loadUser(ctx context.Context, id string) (adminUser, error) {
	var u adminUser
	err := s.DB.Svc.QueryRow(ctx, `
		select id::text, email::text, coalesce(name,''), email_verified,
		       disabled_at, last_sign_in_at, created_at
		  from core.users where id=$1`, id).
		Scan(&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.BannedUntil, &u.LastSignInAt, &u.CreatedAt)
	u.Disabled = u.BannedUntil != nil
	u.UserMetadata = map[string]string{"name": u.Name}
	return u, err
}

// isUUID valida o formato canônico 8-4-4-4-12 (hex). Não valida versão: o
// Postgres aceita qualquer UUID canônico e é ele quem decide.
func isUUID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		switch i {
		case 8, 13, 18, 23:
			if v[i] != '-' {
				return false
			}
		default:
			c := v[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// adminUserTenant devolve o tenant principal do usuário (owner primeiro) para
// a auditoria. "" quando o usuário não tem vínculo.
func (s *Server) adminUserTenant(ctx context.Context, userID string) string {
	if s.DB == nil || s.DB.Svc == nil || !isUUID(userID) {
		return ""
	}
	var id string
	err := s.DB.Svc.QueryRow(ctx, `
		select m.tenant_id::text
		  from core.tenant_members m
		 where m.user_id = $1::uuid
		 order by (m.role = 'owner') desc, m.created_at
		 limit 1`, userID).Scan(&id)
	if err != nil {
		return ""
	}
	return id
}

// adminAudit registra uma ação administrativa em core.audit_logs. É
// best-effort: auditoria indisponível não pode derrubar a operação; a falha é
// logada como warning. O tenant vem de metadata["tenant_id"], do vínculo do
// usuário alvo ou, por último, do X-Tenant-ID da chamada de serviço.
func (s *Server) adminAudit(ctx context.Context, r *http.Request, action, entity, entityID string, metadata map[string]any) {
	if s.DB == nil || s.DB.Svc == nil || r == nil {
		return
	}
	if metadata == nil {
		metadata = map[string]any{}
	}

	tenantID := ""
	if v, ok := metadata["tenant_id"].(string); ok && isUUID(v) {
		tenantID = v
	}
	if tenantID == "" && entity == "user" {
		tenantID = s.adminUserTenant(ctx, entityID)
	}
	if tenantID == "" {
		if v := strings.TrimSpace(r.Header.Get("X-Tenant-ID")); isUUID(v) {
			tenantID = v
		}
	}
	if tenantID == "" {
		if s.Log != nil {
			s.Log.Warn("audit: tenant desconhecido; evento não registrado",
				"action", action, "entity", entity, "entity_id", entityID)
		}
		return
	}

	// X-User-ID é o usuário ator numa chamada de serviço; qualquer outra coisa
	// vira NULL (a coluna é uuid).
	userID := ""
	if v := strings.TrimSpace(r.Header.Get("X-User-ID")); isUUID(v) {
		userID = v
	}

	raw, err := json.Marshal(metadata)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("audit: metadata inválida", "action", action, "err", err)
		}
		return
	}

	ip := httpx.ClientIPWithTrusted(r, s.TrustedProxies)
	// Timeout próprio: auditoria lenta não segura a resposta administrativa.
	actx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = s.DB.Svc.Exec(actx, `
		insert into core.audit_logs
		    (tenant_id, user_id, action, entity, entity_id, ip, metadata)
		values ($1::uuid, nullif($2,'')::uuid, $3, nullif($4,''), nullif($5,''),
		        nullif($6,'')::inet, $7::jsonb)`,
		tenantID, userID, action, entity, entityID, ip, raw)
	if err != nil && s.Log != nil {
		s.Log.Warn("audit: falha ao registrar", "action", action, "entity", entity,
			"entity_id", entityID, "err", err)
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
