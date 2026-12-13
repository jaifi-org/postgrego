package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/postgrego/postgrego/core-api/internal/db"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
)

// LoadTypes mapeia table → column → tipo SQL formatado (ex.: "uuid", "text[]",
// "jsonb"). Usado para converter filtros e valores com cast explícito.
func LoadTypes(ctx context.Context, d *db.DB, schemas []string) (map[string]map[string]string, error) {
	rows, err := d.Svc.Query(ctx, `
		select c.relname, a.attname, format_type(a.atttypid, a.atttypmod)
		  from pg_class c
		  join pg_namespace n on n.oid = c.relnamespace
		  join pg_attribute a on a.attrelid = c.oid and a.attnum > 0 and not a.attisdropped
		 where n.nspname = any($1) and c.relkind = 'r'`, schemas)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]string)
	for rows.Next() {
		var t, c, typ string
		if err := rows.Scan(&t, &c, &typ); err != nil {
			return nil, err
		}
		if out[t] == nil {
			out[t] = make(map[string]string)
		}
		out[t][c] = typ
	}
	return out, rows.Err()
}

// ValidateCatalog falha cedo se o manifesto apontar para tabela/coluna
// inexistente no banco. É o substitute do antigo allowlist compilado.
func ValidateCatalog(ctx context.Context, d *db.DB, reg *Registry) error {
	if len(reg.Tables) == 0 {
		return nil
	}
	rows, err := d.Svc.Query(ctx, `
		select table_schema, table_name, column_name
		  from information_schema.columns
		 where table_schema = any($1)`, reg.Schemas())
	if err != nil {
		return err
	}
	defer rows.Close()
	catalog := map[string]map[string]bool{}
	for rows.Next() {
		var schema, table, col string
		if err := rows.Scan(&schema, &table, &col); err != nil {
			return err
		}
		key := schema + "." + table
		if catalog[key] == nil {
			catalog[key] = map[string]bool{}
		}
		catalog[key][col] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for name, def := range reg.Tables {
		cols := catalog[def.Schema+"."+name]
		if cols == nil {
			return fmt.Errorf("manifesto: tabela %s.%s não existe", def.Schema, name)
		}
		if !cols[def.PK] {
			return fmt.Errorf("manifesto: %s.%s sem coluna pk %q", def.Schema, name, def.PK)
		}
		if !def.ServiceOnly && !cols["tenant_id"] {
			return fmt.Errorf("manifesto: %s.%s não tem tenant_id (use service_only para tabela global)", def.Schema, name)
		}
		if def.HasUser && !cols["user_id"] {
			return fmt.Errorf("manifesto: %s.%s declara has_user sem coluna user_id", def.Schema, name)
		}
		for _, list := range [][]string{def.Readable, def.Writable, def.Filterable, def.Orderable} {
			for _, c := range list {
				if !cols[c] {
					return fmt.Errorf("manifesto: %s.%s não tem coluna %q", def.Schema, name, c)
				}
			}
		}
	}
	return nil
}

func (s *Server) tableDef(w http.ResponseWriter, r *http.Request) (string, TableDef, bool) {
	name := r.PathValue("table")
	def, ok := s.Tables[name]
	if !ok || (def.ServiceOnly && !isService(r)) {
		httpx.Error(w, http.StatusNotFound, "unknown_table", "tabela não exposta")
		return "", TableDef{}, false
	}
	return name, def, true
}

// scopeTable valida o tipo de tabela e o papel do chamador contra o escopo da
// chamada. A service key (backend confiável) ignora read_roles/write_roles; o
// usuário do JWT precisa ter o papel liberado na operação.
func (s *Server) scopeTable(w http.ResponseWriter, def TableDef, sc dataScope, write bool) bool {
	if def.ServiceOnly && !sc.all {
		httpx.Error(w, http.StatusBadRequest, "global_table",
			"tabela global exige service key com X-Tenant-ID: *")
		return false
	}
	if sc.service {
		return true
	}
	role := sc.tenant.Role
	allowed := def.CanReadRole(role)
	action := "ler"
	if write {
		allowed = def.CanWriteRole(role)
		action = "gravar"
	}
	if !allowed {
		httpx.Error(w, http.StatusForbidden, "forbidden_role",
			fmt.Sprintf("papel %q não pode %s esta tabela", role, action))
		return false
	}
	return true
}

func (s *Server) tenant(r *http.Request) db.Tenant {
	c := claims(r)
	return db.Tenant{ID: c.TenantID, UserID: c.Subject, Role: c.Role}
}

func ident(s string) string { return pgx.Identifier{s}.Sanitize() }

func (s *Server) listData(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok {
		return
	}
	if !s.scopeTable(w, def, sc, false) {
		return
	}
	tenantID := sc.tenant.ID
	if sc.all || s.Types[name]["tenant_id"] == "" {
		tenantID = ""
	}
	b, err := newQueryBuilder(def.Schema, name, def, s.Types[name], tenantID, r.URL.Query())
	if err != nil {
		writeQueryError(w, err)
		return
	}

	body := "[]"
	var total int64
	head := r.URL.Query().Get("head") == "true"
	err = s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		if b.count {
			if err := tx.QueryRow(r.Context(), b.countSQL(), b.args...).Scan(&total); err != nil {
				return err
			}
		}
		if head {
			return nil
		}
		return tx.QueryRow(r.Context(),
			fmt.Sprintf(`select coalesce(json_agg(x), '[]'::json)::text from (%s) x`, b.listSQL()),
			b.args...).Scan(&body)
	})
	if err != nil {
		s.dbError(w, err)
		return
	}
	if b.count {
		w.Header().Set("Content-Range", contentRange(b.offset, b.limit, total))
		w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	}
	writeJSONRaw(w, body)
}

// contentRange monta o Content-Range (RFC 7233) para a página devolvida.
// Com total zero ou offset além do fim não existe intervalo válido: usa-se
// "*/total" em vez de um intervalo invertido (0--1/0, 1000-1000/500).
func contentRange(offset, limit int, total int64) string {
	if total <= 0 {
		return "*/0"
	}
	if offset < 0 {
		offset = 0
	}
	if int64(offset) >= total {
		return fmt.Sprintf("*/%d", total)
	}
	end := offset + limit - 1
	if limit < 1 {
		end = offset
	}
	if int64(end) >= total {
		end = int(total) - 1
	}
	return fmt.Sprintf("%d-%d/%d", offset, end, total)
}

func (s *Server) getData(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok || def.NoSingle {
		if ok {
			httpx.Error(w, http.StatusBadRequest, "no_single", "tabela usa chave composta; use filtros")
		}
		return
	}
	if !s.scopeTable(w, def, sc, false) {
		return
	}
	cols := readableCols(def, s.Types[name])
	selectList := make([]string, 0, len(cols))
	for _, c := range cols {
		selectList = append(selectList, ident(c))
	}
	where := ident(def.PK) + " = $2"
	args := []any{r.PathValue("id")}
	if !sc.all && s.Types[name]["tenant_id"] != "" {
		where = "tenant_id = $1 and " + where
		args = []any{sc.tenant.ID, r.PathValue("id")}
	}
	sql := fmt.Sprintf(
		`select to_jsonb(x)::text from (
		   select %s from %s where %s
		 ) x`,
		strings.Join(selectList, ", "), qualify(def.Schema, name), where)

	var body string
	err := s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), sql, args...).Scan(&body)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "registro não encontrado")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	writeJSONRaw(w, body)
}

func (s *Server) createData(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok {
		return
	}
	raw, isArray, err := decodeAny(w, r, 4<<20)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	rows, err := normalizeRows(raw, isArray)
	if err != nil || len(rows) == 0 || len(rows) > 500 {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "corpo deve ser um objeto ou array de 1..500 objetos")
		return
	}
	for _, row := range rows {
		if len(row) == 0 {
			httpx.Error(w, http.StatusBadRequest, "empty_body",
				"corpo vazio: envie ao menos uma coluna")
			return
		}
	}

	if !s.scopeTable(w, def, sc, true) {
		return
	}
	hasTenant := s.Types[name]["tenant_id"] != ""
	conflict, err := parseOnConflict(r.URL.Query().Get("on_conflict"), def)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_query", err.Error())
		return
	}
	for _, c := range conflict {
		if s.Types[name][c] == "" {
			httpx.Error(w, http.StatusBadRequest, "bad_column", "on_conflict com coluna inexistente: "+c)
			return
		}
	}
	for _, row := range rows {
		for k := range row {
			if (k == "tenant_id" || k == "user_id") && sc.all {
				continue
			}
			if !def.CanWriteCreate(k) {
				httpx.Error(w, http.StatusBadRequest, "bad_column", "coluna não gravável: "+k)
				return
			}
			if def.OpenWrite && s.Types[name][k] == "" {
				httpx.Error(w, http.StatusBadRequest, "bad_column", "coluna inexistente: "+k)
				return
			}
		}
		if !hasTenant {
			// tabela global: nada a injetar
		} else if sc.all {
			t, _ := row["tenant_id"].(string)
			if t == "" {
				// Convenção do legado: user_id denormaliza o dono do tenant.
				if u, _ := row["user_id"].(string); u != "" {
					t = u
				} else if name == "profiles" {
					// profiles usa id = user id e não tem user_id.
					if id, _ := row["id"].(string); id != "" {
						t = id
					}
				}
			}
			if t == "" {
				httpx.Error(w, http.StatusBadRequest, "missing_tenant",
					"chamada cross-tenant exige tenant_id (ou user_id) no corpo")
				return
			}
			row["tenant_id"] = t
		} else {
			row["tenant_id"] = sc.tenant.ID
		}
		if def.HasUser {
			switch {
			case sc.all:
				// cross-tenant: user_id explícito no corpo
				if u, _ := row["user_id"].(string); u == "" {
					httpx.Error(w, http.StatusBadRequest, "missing_user",
						"chamada cross-tenant exige user_id no corpo")
					return
				}
			case sc.service && sc.userID != "":
				row["user_id"] = sc.userID
			default:
				// Convenção do produto: user_id denormaliza o dono do tenant
				// (tenant_id = id do owner), inclusive para membros da equipe.
				row["user_id"] = sc.tenant.ID
			}
		}
	}

	colsRead := readableCols(def, s.Types[name])
	selectList := make([]string, 0, len(colsRead))
	for _, c := range colsRead {
		selectList = append(selectList, ident(c))
	}
	projection := strings.Join(selectList, ", ")

	results := make([]string, 0, len(rows))
	err = s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		for _, row := range rows {
			colsList, placeholders, args, err := s.buildValues(name, row)
			if err != nil {
				return err
			}
			suffix := ""
			if len(conflict) > 0 || r.URL.Query().Get("ignore_duplicates") == "true" {
				suffix = upsertClause(name, hasTenant, conflict, row,
					r.URL.Query().Get("ignore_duplicates") == "true")
			}
			sql := fmt.Sprintf(
				`with ins as (
				   insert into %s (%s) values (%s) %s returning *
				 ) select to_jsonb(x)::text from (select %s from ins) x`,
				qualify(def.Schema, name), strings.Join(colsList, ", "), strings.Join(placeholders, ", "),
				suffix, projection)
			var body string
			switch err := tx.QueryRow(r.Context(), sql, args...).Scan(&body); {
			case err == nil:
				results = append(results, body)
			case errors.Is(err, pgx.ErrNoRows):
				// ON CONFLICT DO NOTHING: nenhuma linha retornada.
				continue
			default:
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.dbError(w, err)
		return
	}
	if isArray {
		writeJSONRawStatus(w, http.StatusCreated, "["+strings.Join(results, ",")+"]")
		return
	}
	if len(results) == 0 {
		writeJSONRawStatus(w, http.StatusCreated, "null")
		return
	}
	writeJSONRawStatus(w, http.StatusCreated, results[0])
}

// patchDataBulk atualiza por filtros (PATCH /api/data/{table}?eq.col=...).
func (s *Server) patchDataBulk(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok {
		return
	}
	if !s.scopeTable(w, def, sc, true) {
		return
	}
	tenantID := sc.tenant.ID
	if sc.all || s.Types[name]["tenant_id"] == "" {
		tenantID = ""
	}
	b, err := newQueryBuilder(def.Schema, name, def, s.Types[name], tenantID, r.URL.Query())
	if err != nil {
		writeQueryError(w, err)
		return
	}
	if b.noUserFilter() && r.URL.Query().Get("all") != "true" {
		httpx.Error(w, http.StatusBadRequest, "filter_required",
			"atualização em massa exige ao menos um filtro (ou all=true)")
		return
	}
	in, err := decodeObject(w, r, 1<<20)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if len(in) == 0 {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "nada para atualizar")
		return
	}
	for k := range in {
		if !def.CanWrite(k) {
			httpx.Error(w, http.StatusBadRequest, "bad_column", "coluna não gravável: "+k)
			return
		}
	}
	colsList, placeholders, vargs, err := buildValuesAt(name, in, s.Types[name], len(b.args)+1)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_value", err.Error())
		return
	}
	set := make([]string, 0, len(colsList))
	for i := range colsList {
		set = append(set, colsList[i]+" = "+placeholders[i])
	}
	args := append(b.args, vargs...)
	colsRead := readableCols(def, s.Types[name])
	selectList := make([]string, 0, len(colsRead))
	for _, c := range colsRead {
		selectList = append(selectList, ident(c))
	}
	sql := fmt.Sprintf(
		`with upd as (
		   update %s set %s where %s returning *
		 ) select coalesce(json_agg(x), '[]'::json)::text from (select %s from upd) x`,
		qualify(def.Schema, name), strings.Join(set, ", "), b.whereSQL(), strings.Join(selectList, ", "))

	var body string
	err = s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), sql, args...).Scan(&body)
	})
	if err != nil {
		s.dbError(w, err)
		return
	}
	writeJSONRaw(w, body)
}

// deleteDataBulk remove por filtros (DELETE /api/data/{table}?eq.col=...).
func (s *Server) deleteDataBulk(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok {
		return
	}
	if !s.scopeTable(w, def, sc, true) {
		return
	}
	tenantID := sc.tenant.ID
	if sc.all || s.Types[name]["tenant_id"] == "" {
		tenantID = ""
	}
	b, err := newQueryBuilder(def.Schema, name, def, s.Types[name], tenantID, r.URL.Query())
	if err != nil {
		writeQueryError(w, err)
		return
	}
	if b.noUserFilter() && r.URL.Query().Get("all") != "true" {
		httpx.Error(w, http.StatusBadRequest, "filter_required",
			"exclusão em massa exige ao menos um filtro (ou all=true)")
		return
	}
	var n int64
	err = s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(),
			fmt.Sprintf(`delete from %s where %s`, qualify(def.Schema, name), b.whereSQL()), b.args...)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		s.dbError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int64{"deleted": n})
}

func normalizeRows(raw any, isArray bool) ([]map[string]any, error) {
	if !isArray {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, errors.New("esperava objeto")
		}
		return []map[string]any{m}, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, errors.New("esperava array")
	}
	out := make([]map[string]any, 0, len(arr))
	for _, v := range arr {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("array contém item que não é objeto")
		}
		out = append(out, m)
	}
	return out, nil
}

// parseOnConflict valida e devolve as colunas do ON CONFLICT.
func parseOnConflict(raw string, def TableDef) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var out []string
	for _, c := range strings.Split(raw, ",") {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if !def.CanRead(c) {
			return nil, fmt.Errorf("on_conflict com coluna inválida: %s", c)
		}
		out = append(out, c)
	}
	return out, nil
}

// upsertClause monta o ON CONFLICT. Em tabela com tenant, o DO UPDATE só pode
// tocar a linha do mesmo tenant: sem esse guard, um upsert de serviço com
// X-Tenant-ID: * atualizaria a linha de outro tenant (a PK sozinha não basta).
// Colunas de identidade/ciclo de vida ficam fora do SET.
func upsertClause(table string, hasTenant bool, conflict []string, row map[string]any, ignoreDuplicates bool) string {
	quoted := make([]string, 0, len(conflict))
	for _, c := range conflict {
		quoted = append(quoted, ident(c))
	}
	target := ""
	if len(quoted) > 0 {
		target = " (" + strings.Join(quoted, ", ") + ")"
	}
	if ignoreDuplicates {
		return "on conflict" + target + " do nothing"
	}
	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sets []string
	for _, k := range keys {
		if updateProtected[k] || containsString(conflict, k) {
			continue
		}
		sets = append(sets, ident(k)+" = excluded."+ident(k))
	}
	if len(sets) == 0 {
		return "on conflict" + target + " do nothing"
	}
	sql := fmt.Sprintf("on conflict%s do update set %s", target, strings.Join(sets, ", "))
	if hasTenant {
		col := ident("tenant_id")
		sql += fmt.Sprintf(" where %s.%s = excluded.%s", ident(table), col, col)
	}
	return sql
}

func (s *Server) patchData(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok {
		return
	}
	if def.NoSingle {
		httpx.Error(w, http.StatusBadRequest, "no_single", "tabela usa chave composta; use filtros")
		return
	}
	if !s.scopeTable(w, def, sc, true) {
		return
	}
	in, err := decodeObject(w, r, 1<<20)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if len(in) == 0 {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "nada para atualizar")
		return
	}
	for k := range in {
		if !def.CanWrite(k) {
			httpx.Error(w, http.StatusBadRequest, "bad_column", "coluna não gravável: "+k)
			return
		}
	}

	colsList, placeholders, args, err := s.buildValues(name, in)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_value", err.Error())
		return
	}
	set := make([]string, 0, len(colsList))
	for i := range colsList {
		set = append(set, colsList[i]+" = "+placeholders[i])
	}
	colsRead := readableCols(def, s.Types[name])
	selectList := make([]string, 0, len(colsRead))
	for _, c := range colsRead {
		selectList = append(selectList, ident(c))
	}
	where := ""
	if !sc.all && s.Types[name]["tenant_id"] != "" {
		args = append(args, sc.tenant.ID)
		where = fmt.Sprintf("tenant_id = $%d and ", len(args))
	}
	args = append(args, r.PathValue("id"))
	sql := fmt.Sprintf(
		`with upd as (
		   update %s set %s where %s%s = $%d returning *
		 ) select to_jsonb(x)::text from (select %s from upd) x`,
		qualify(def.Schema, name), strings.Join(set, ", "), where, ident(def.PK), len(args),
		strings.Join(selectList, ", "))

	var body string
	err = s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), sql, args...).Scan(&body)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "not_found", "registro não encontrado")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	writeJSONRaw(w, body)
}

func (s *Server) deleteData(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.scope(w, r)
	if !ok {
		return
	}
	name, def, ok := s.tableDef(w, r)
	if !ok {
		return
	}
	if def.NoSingle {
		httpx.Error(w, http.StatusBadRequest, "no_single", "tabela usa chave composta; use filtros")
		return
	}
	if !s.scopeTable(w, def, sc, true) {
		return
	}
	where, args := ident(def.PK)+" = $2", []any{r.PathValue("id")}
	if !sc.all && s.Types[name]["tenant_id"] != "" {
		where = "tenant_id = $1 and " + where
		args = []any{sc.tenant.ID, r.PathValue("id")}
	}
	sql := fmt.Sprintf(
		`with del as (delete from %s where %s returning 1)
		 select count(*) from del`, qualify(def.Schema, name), where)

	var n int
	err := s.withScope(r.Context(), sc, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), sql, args...).Scan(&n)
	})
	if err != nil {
		s.dbError(w, err)
		return
	}
	if n == 0 {
		httpx.Error(w, http.StatusNotFound, "not_found", "registro não encontrado")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// buildValues monta colunas, placeholders (com cast por tipo) e argumentos.
func (s *Server) buildValues(table string, in map[string]any) ([]string, []string, []any, error) {
	return buildValuesAt(table, in, s.Types[table], 1)
}

func buildValuesAt(table string, in map[string]any, types map[string]string, start int) ([]string, []string, []any, error) {
	var (
		colsList, placeholders []string
		args                   []any
	)
	for col, val := range in {
		typ := ""
		if types != nil {
			typ = types[col]
		}
		ph, v, err := placeholderFor(typ, val, start+len(args))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", col, err)
		}
		colsList = append(colsList, ident(col))
		placeholders = append(placeholders, ph)
		args = append(args, v)
	}
	return colsList, placeholders, args, nil
}

func placeholderFor(typ string, val any, n int) (string, any, error) {
	bind := fmt.Sprintf("$%d", n)
	switch {
	case typ == "jsonb" || typ == "json":
		b, err := json.Marshal(val)
		if err != nil {
			return "", nil, err
		}
		return bind + "::jsonb", string(b), nil
	case strings.HasSuffix(typ, "[]"):
		arr, ok := val.([]any)
		if !ok {
			return "", nil, errors.New("valor deveria ser array")
		}
		return bind + "::" + typ, pgArray(arr), nil
	default:
		if m, ok := val.(map[string]any); ok {
			b, err := json.Marshal(m)
			if err != nil {
				return "", nil, err
			}
			return bind, string(b), nil
		}
		return bind, val, nil
	}
}

func pgArray(vals []any) string {
	parts := make([]string, 0, len(vals))
	for _, v := range vals {
		if v == nil {
			parts = append(parts, "NULL")
			continue
		}
		s := fmt.Sprint(v)
		s = strings.ReplaceAll(s, `\`, `\\`)
		s = strings.ReplaceAll(s, `"`, `\"`)
		parts = append(parts, `"`+s+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func decodeAny(w http.ResponseWriter, r *http.Request, max int64) (any, bool, error) {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false, err
	}
	_, isArray := v.([]any)
	return v, isArray, nil
}

func decodeObject(w http.ResponseWriter, r *http.Request, max int64) (map[string]any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func writeJSONRaw(w http.ResponseWriter, body string) {
	writeJSONRawStatus(w, http.StatusOK, body)
}

func writeJSONRawStatus(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// dbError traduz SQLSTATE em HTTP (RFC B13).
func (s *Server) dbError(w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			httpx.Error(w, http.StatusConflict, "conflict", "registro duplicado")
			return
		case "23503":
			httpx.Error(w, http.StatusBadRequest, "fk_violation", "referência inexistente")
			return
		case "23502":
			httpx.Error(w, http.StatusBadRequest, "not_null", "campo obrigatório ausente")
			return
		case "23514":
			httpx.Error(w, http.StatusBadRequest, "constraint_violation", "valor viola uma restrição")
			return
		case "42501":
			httpx.Error(w, http.StatusForbidden, "forbidden", "sem permissão")
			return
		case "22P02":
			httpx.Error(w, http.StatusBadRequest, "bad_value", "valor inválido")
			return
		case "42883":
			httpx.Error(w, http.StatusBadRequest, "bad_operator", "operador inválido para o tipo da coluna")
			return
		case "42703", "42P01":
			// Manifesto/tipos fora de sincronia com o banco: erro de contrato,
			// não do cliente. Fica explícito no log e não vira 500 opaco.
			s.Log.Warn("db: schema divergente do manifesto", "code", pgErr.Code, "err", err)
			httpx.Error(w, http.StatusBadRequest, "schema_mismatch", "coluna ou tabela não existe no schema")
			return
		case "57014":
			httpx.Error(w, http.StatusGatewayTimeout, "timeout", "consulta cancelada por timeout")
			return
		case "40001", "40P01":
			httpx.Error(w, http.StatusConflict, "conflict_retry", "conflito concorrente; tente novamente")
			return
		}
	}
	s.Log.Error("db", "err", err)
	httpx.Error(w, http.StatusInternalServerError, "internal", "erro interno")
}
