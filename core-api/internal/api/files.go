package api

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
	"github.com/postgrego/postgrego/core-api/internal/storage"
)

// uploadSlots limita quantos uploads podem estar lendo o corpo ao mesmo tempo.
// A leitura do corpo não usa o pool de serviço; sem esse teto, uploads lentos
// seguram conexões do banco (pool_max_conns=6) antes de qualquer SQL. O valor
// fica abaixo do pool para que o restante continue atendendo os outros tenants.
const uploadSlotsN = 4

var (
	uploadSlots = make(chan struct{}, uploadSlotsN)
	// uploadSlotWait é curto de propósito: com o teto atingido é melhor
	// devolver 503 do que empilhar uploads lentos.
	uploadSlotWait = 300 * time.Millisecond
)

// uploadAcquireTimeout é o teto para pegar uma conexão do pool de serviço
// depois que o corpo já está em disco.
const uploadAcquireTimeout = 5 * time.Second

// acquireUploadSlot reserva um slot de upload, desistindo após uploadSlotWait.
func acquireUploadSlot(ctx context.Context) (release func(), err error) {
	wctx, cancel := context.WithTimeout(ctx, uploadSlotWait)
	defer cancel()
	select {
	case uploadSlots <- struct{}{}:
		return func() { <-uploadSlots }, nil
	case <-wctx.Done():
		return nil, wctx.Err()
	}
}

// fileMeta é o registro de core.files devolvido ao cliente.
type fileMeta struct {
	ID        string    `json:"id"`
	Bucket    string    `json:"bucket"`
	Path      string    `json:"path"`
	MimeType  string    `json:"mime_type"`
	SizeBytes int64     `json:"size_bytes"`
	SHA256    string    `json:"sha256,omitempty"`
	Public    bool      `json:"public"`
	CreatedAt time.Time `json:"created_at"`
}

// filePath separa bucket e caminho, rejeitando buckets fora da allowlist.
func (s *Server) filePath(w http.ResponseWriter, r *http.Request) (bucket, name string, ok bool) {
	bucket = r.PathValue("bucket")
	if _, ok := s.Buckets[bucket]; !ok {
		httpx.Error(w, http.StatusNotFound, "unknown_bucket", "bucket não exposto")
		return "", "", false
	}
	name = strings.TrimPrefix(r.PathValue("path"), "/")
	name = path.Clean(name)
	if name == "" || name == "." || strings.HasPrefix(name, "..") || strings.Contains(name, "\x00") {
		httpx.Error(w, http.StatusBadRequest, "bad_path", "caminho inválido")
		return "", "", false
	}
	return bucket, name, true
}

// downloadFile serve o blob apenas se ele pertence ao tenant do token.
// A consulta a core.files roda como app_user, então a RLS é a autoridade:
// um arquivo de outro tenant simplesmente não existe para esta sessão.
func (s *Server) downloadFile(w http.ResponseWriter, r *http.Request) {
	bucket, name, ok := s.filePath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	var (
		mimeType string
		size     int64
		err      error
	)
	query := func(q rowQuerier, tenant string) error {
		sql := `select coalesce(mime_type, ''), size_bytes
			  from core.files
			 where bucket = $1 and path = $2 and deleted_at is null`
		args := []any{bucket, name}
		if tenant != "" {
			sql += ` and tenant_id = $3`
			args = append(args, tenant)
		}
		return q.QueryRow(ctx, sql, args...).Scan(&mimeType, &size)
	}
	if isService(r) {
		err = query(s.DB.Svc, serviceTenantFilter(r))
	} else {
		err = s.DB.WithTenantTx(ctx, s.tenant(r), func(tx pgx.Tx) error { return query(tx, "") })
	}
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "arquivo não encontrado")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	s.serveBlob(w, r, bucket, name, mimeType, size)
}

// publicFile serve apenas buckets públicos, sem autenticação.
func (s *Server) publicFile(w http.ResponseWriter, r *http.Request) {
	bucket, name, ok := s.filePath(w, r)
	if !ok {
		return
	}
	if !s.Buckets[bucket].Public {
		httpx.Error(w, http.StatusNotFound, "not_found", "arquivo não encontrado")
		return
	}
	var (
		mimeType string
		size     int64
	)
	err := s.DB.Svc.QueryRow(r.Context(), `
		select coalesce(mime_type, ''), size_bytes
		  from core.files
		 where bucket = $1 and path = $2 and deleted_at is null`,
		bucket, name).Scan(&mimeType, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "arquivo não encontrado")
		return
	}
	if err != nil {
		s.Log.Error("public file", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "erro interno")
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	s.serveBlob(w, r, bucket, name, mimeType, size)
}

// serveBlob abre o arquivo no volume e responde com suporte a Range.
func (s *Server) serveBlob(w http.ResponseWriter, r *http.Request, bucket, name, mimeType string, size int64) {
	f, err := s.Store.Open(bucket, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.Log.Error("storage: blob ausente para registro", "bucket", bucket, "path", name)
			httpx.Error(w, http.StatusInternalServerError, "storage_missing", "arquivo indisponível")
			return
		}
		s.Log.Error("storage: falha ao abrir", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "erro interno")
		return
	}
	defer f.Close()

	if mimeType == "" {
		mimeType = mime.TypeByExtension(path.Ext(name))
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	// Recalcula pelo conteúdo: protege também os arquivos legados, cujo
	// mime_type no banco pode ter sido gravado a partir do header do cliente.
	head := make([]byte, 512)
	n, _ := f.Read(head)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		s.Log.Error("storage: seek", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "erro interno")
		return
	}
	effective, active := sniffMIME(name, head[:n])
	if effective == "" {
		effective = mimeType
	}
	w.Header().Set("Content-Type", effective)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, max-age=300")
	}
	if active {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
	} else if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	}
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	http.ServeContent(w, r, path.Base(name), time.Time{}, f)
}

// uploadFile grava o corpo em /data/storage e registra/atualiza core.files.
//
// A ordem importa:
//  1. limitar uploads concorrentes e drenar o corpo para um arquivo temporário
//     no volume do storage — nenhuma conexão de banco é segurada aqui;
//  2. só então pegar a conexão de serviço, o advisory lock do caminho e checar
//     o dono atual;
//  3. instalar o blob preservando a versão anterior (.bak) e gravar os
//     metadados; falha de banco faz rollback do blob, sucesso faz commit.
//
// O advisory lock serializa o caminho porque core.files tem UNIQUE
// (bucket, path) global: sem ele, dois tenants disputando o mesmo caminho
// poderiam sobrescrever o blob um do outro antes da checagem de dono.
func (s *Server) uploadFile(w http.ResponseWriter, r *http.Request) {
	bucket, name, ok := s.filePath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tenantID, userID, err := s.storageOwner(w, r)
	if err != nil {
		return
	}

	release, err := acquireUploadSlot(ctx)
	if err != nil {
		httpx.Error(w, http.StatusServiceUnavailable, "upload_busy", "muitos uploads em andamento; tente novamente")
		return
	}
	defer release()

	// Corpo inteiro em disco antes de qualquer acesso ao banco.
	staged, err := s.Store.Stage(r.Body, s.MaxUpload)
	if err != nil {
		if errors.Is(err, storage.ErrTooLarge) {
			httpx.Error(w, http.StatusRequestEntityTooLarge, "too_large",
				"upload excede o limite de "+strconv.FormatInt(s.MaxUpload, 10)+" bytes")
			return
		}
		s.Log.Error("storage: stage", "err", err, "bucket", bucket, "path", name)
		httpx.Error(w, http.StatusBadRequest, "bad_upload", "falha ao gravar arquivo")
		return
	}
	defer staged.Discard()

	// Sniffa o conteúdo antes de salvar; o header do cliente não é confiável.
	head, err := staged.Head(512)
	if err != nil {
		s.Log.Error("storage: ler cabeçalho", "err", err, "bucket", bucket, "path", name)
		httpx.Error(w, http.StatusBadRequest, "bad_upload", "falha ao gravar arquivo")
		return
	}
	contentType, _ := sniffMIME(name, head)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	acqCtx, cancel := context.WithTimeout(ctx, uploadAcquireTimeout)
	conn, err := s.DB.Svc.Acquire(acqCtx)
	cancel()
	if err != nil {
		s.Log.Error("storage: acquire", "err", err)
		httpx.Error(w, http.StatusServiceUnavailable, "unavailable", "tente novamente")
		return
	}
	defer conn.Release()

	lockKey := bucket + "/" + name
	var locked bool
	if err := conn.QueryRow(ctx, `select pg_try_advisory_lock(hashtextextended($1, 0))`, lockKey).Scan(&locked); err != nil {
		s.dbError(w, err)
		return
	}
	if !locked {
		httpx.Error(w, http.StatusConflict, "busy", "outra gravação em andamento para este arquivo")
		return
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx),
			`select pg_advisory_unlock(hashtextextended($1, 0))`, lockKey)
	}()

	// Dono atual (se houver) antes de tocar no blob.
	var owner string
	switch err := conn.QueryRow(ctx,
		`select tenant_id::text from core.files where bucket = $1 and path = $2`,
		bucket, name).Scan(&owner); {
	case err == nil:
		if owner != tenantID {
			// Não revela nada sobre o arquivo do outro tenant.
			httpx.Error(w, http.StatusConflict, "conflict", "caminho já utilizado")
			return
		}
	case errors.Is(err, pgx.ErrNoRows):
		// novo arquivo
	default:
		s.dbError(w, err)
		return
	}

	commit, rollback, err := s.Store.Install(bucket, name, staged)
	if err != nil {
		s.Log.Error("storage: instalar", "err", err, "bucket", bucket, "path", name)
		httpx.Error(w, http.StatusBadRequest, "bad_upload", "falha ao gravar arquivo")
		return
	}

	shaBytes, _ := hex.DecodeString(staged.SHA256)

	var meta fileMeta
	err = conn.QueryRow(ctx, `
		insert into core.files (tenant_id, bucket, path, mime_type, size_bytes, sha256, created_by)
		values ($1, $2, $3, $4, $5, $6, $7)
		on conflict (bucket, path) do update
		   set mime_type = excluded.mime_type,
		       size_bytes = excluded.size_bytes,
		       sha256 = excluded.sha256,
		       deleted_at = null,
		       created_by = excluded.created_by
		 where core.files.tenant_id = excluded.tenant_id
		returning id::text, bucket, path, coalesce(mime_type,''), size_bytes, public, created_at`,
		tenantID, bucket, name, contentType, staged.Size, shaBytes, userID).
		Scan(&meta.ID, &meta.Bucket, &meta.Path, &meta.MimeType, &meta.SizeBytes, &meta.Public, &meta.CreatedAt)
	if err != nil {
		// Metadados não gravaram: devolve o blob anterior ao lugar em vez de
		// apagar o arquivo recém-escrito (que perderia as duas versões).
		rollback()
		s.Log.Error("storage: registrar arquivo", "err", err, "bucket", bucket, "path", name)
		s.dbError(w, err)
		return
	}
	commit()
	meta.SHA256 = staged.SHA256
	httpx.JSON(w, http.StatusCreated, meta)
}

// deleteFile faz remoção lógica (o blob fica preservado para auditoria).
func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	bucket, name, ok := s.filePath(w, r)
	if !ok {
		return
	}
	tenantID, _, err := s.storageOwner(w, r)
	if err != nil {
		return
	}
	var n int
	err = s.DB.WithServiceTx(r.Context(), func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), `
			with del as (
			  update core.files set deleted_at = now()
			   where bucket = $1 and path = $2 and tenant_id = $3 and deleted_at is null
			  returning 1)
			select count(*) from del`, bucket, name, tenantID).Scan(&n)
	})
	if err != nil {
		s.dbError(w, err)
		return
	}
	if n == 0 {
		httpx.Error(w, http.StatusNotFound, "not_found", "arquivo não encontrado")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// rowQuerier cobre tanto *pgxpool.Pool quanto pgx.Tx.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// serviceTenantFilter devolve o tenant explícito de uma chamada de serviço.
// Vazio para usuário (a RLS decide) ou para X-Tenant-ID: * (cross-tenant).
func serviceTenantFilter(r *http.Request) string {
	if !isService(r) {
		return ""
	}
	t := strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
	if t == "" || t == "*" {
		return ""
	}
	return t
}

// storageOwner resolve o tenant do upload/remoção. Para o servidor (service
// key), o tenant vem do header X-Tenant-ID, nunca de query string.
func (s *Server) storageOwner(w http.ResponseWriter, r *http.Request) (tenantID string, userID *string, err error) {
	if c := claims(r); c != nil {
		tenantID = c.TenantID
		if tenantID != "*" {
			return tenantID, &c.Subject, nil
		}
	}
	if tenantID == "" {
		tenantID = strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
	}
	if u := strings.TrimSpace(r.Header.Get("X-User-ID")); u != "" {
		userID = &u
	}
	if tenantID == "" {
		httpx.Error(w, http.StatusBadRequest, "missing_tenant", "X-Tenant-ID é obrigatório para chamadas de serviço")
		return "", nil, errors.New("tenant ausente")
	}
	// Token de serviço é cross-tenant ("*"). O dono do arquivo vem do caminho,
	// que é sempre <tenant>/... ou <pasta>/<tenant>/... (ex.: anuncios/<tenant>).
	// Sem isso o INSERT em core.files tenta converter "*" para uuid e falha.
	if tenantID == "*" {
		tenantID = tenantFromStoragePath(r.PathValue("path"))
		if tenantID == "" {
			httpx.Error(w, http.StatusBadRequest, "missing_tenant",
				"chamada de serviço precisa de X-Tenant-ID ou caminho com o tenant")
			return "", nil, errors.New("tenant ausente no caminho")
		}
	}
	return tenantID, userID, nil
}

// tenantFromStoragePath devolve o primeiro segmento do caminho que seja um UUID
// válido (até os três primeiros). Caminhos do storage sempre carregam o dono.
func tenantFromStoragePath(p string) string {
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, seg := range segs {
		if i >= 3 {
			break
		}
		var u pgtype.UUID
		if err := u.Scan(seg); err == nil && u.Valid {
			return seg
		}
	}
	return ""
}

// signedURL gera um link temporário para um arquivo privado.
func (s *Server) signedURL(w http.ResponseWriter, r *http.Request) {
	bucket, name, ok := s.filePath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	exists := func(q rowQuerier, tenant string) error {
		var one int
		sql := `select 1 from core.files
			 where bucket=$1 and path=$2 and deleted_at is null`
		args := []any{bucket, name}
		if tenant != "" {
			sql += ` and tenant_id = $3`
			args = append(args, tenant)
		}
		return q.QueryRow(ctx, sql, args...).Scan(&one)
	}
	var err error
	if isService(r) {
		err = exists(s.DB.Svc, serviceTenantFilter(r))
	} else {
		err = s.DB.WithTenantTx(ctx, s.tenant(r), func(tx pgx.Tx) error { return exists(tx, "") })
	}
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "arquivo não encontrado")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}

	ttl := 60 * time.Second
	if v := r.URL.Query().Get("expires"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			ttl = time.Duration(n) * time.Second
			if ttl > time.Hour {
				ttl = time.Hour
			}
		}
	}
	token := s.JWT.SignPath(bucket+"/"+name, ttl)
	base := s.PublicBase
	if base == "" {
		scheme := "http"
		if r.Header.Get("X-Forwarded-Proto") == "https" || r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	u := base + "/signed/files/" + escapePath(bucket) + "/" + escapePath(name) + "?token=" + token
	httpx.JSON(w, http.StatusOK, map[string]any{
		"signedUrl": u,
		"expiresIn": int(ttl.Seconds()),
	})
}

// signedFile serve um arquivo via link assinado (sem sessão).
func (s *Server) signedFile(w http.ResponseWriter, r *http.Request) {
	bucket, name, ok := s.filePath(w, r)
	if !ok {
		return
	}
	if err := s.JWT.VerifyPath(bucket+"/"+name, r.URL.Query().Get("token")); err != nil {
		httpx.Error(w, http.StatusForbidden, "invalid_signature", "link inválido ou expirado")
		return
	}
	var (
		mimeType string
		size     int64
	)
	err := s.DB.Svc.QueryRow(r.Context(), `
		select coalesce(mime_type, ''), size_bytes
		  from core.files
		 where bucket = $1 and path = $2 and deleted_at is null`,
		bucket, name).Scan(&mimeType, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "arquivo não encontrado")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	s.serveBlob(w, r, bucket, name, mimeType, size)
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}
