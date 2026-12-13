// Package api — manifesto genérico de dados.
//
// O core-api não conhece nenhum produto: tabelas, colunas, buckets e schema
// vêm de um manifesto JSON montado no container (CORE_API_MANIFEST). O mesmo
// binário serve qualquer projeto; o produto é dono do seu manifesto.
package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
)

// Papéis de tenant aceitos em read_roles/write_roles (o mesmo vocabulário do
// JWT emitido em auth).
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

var validTenantRoles = map[string]bool{RoleOwner: true, RoleAdmin: true, RoleMember: true}

// TableDef descreve o que o Auto-CRUD pode expor de uma tabela do manifesto.
type TableDef struct {
	Schema     string   `json:"schema,omitempty"`
	Readable   []string `json:"readable,omitempty"`
	Writable   []string `json:"writable,omitempty"`
	Filterable []string `json:"filterable,omitempty"`
	Orderable  []string `json:"orderable,omitempty"`
	PK         string   `json:"pk"`
	HasUser    bool     `json:"has_user,omitempty"`
	// OpenRead libera leitura de qualquer coluna existente da tabela.
	OpenRead bool `json:"open_read,omitempty"`
	// OpenWrite libera escrita de qualquer coluna existente, exceto as colunas
	// protegidas (id, tenant_id, user_id, created_by, updated_by, role,
	// created_at, updated_at).
	OpenWrite bool `json:"open_write,omitempty"`
	// ServiceOnly: tabela global (sem tenant_id), só com service key "*".
	ServiceOnly bool `json:"service_only,omitempty"`
	// NoSingle: PK composta; rotas por id não se aplicam.
	NoSingle bool `json:"no_single,omitempty"`
	// ReadRoles/WriteRoles restringem a operação aos papéis listados
	// (owner, admin, member). Lista vazia = qualquer papel autenticado no
	// tenant, preservando manifestos antigos. A service key ignora a regra.
	ReadRoles  []string `json:"read_roles,omitempty"`
	WriteRoles []string `json:"write_roles,omitempty"`
}

type BucketDef struct {
	Public bool `json:"public,omitempty"`
}

// Manifest é o contrato de dados de UM projeto (um schema, um conjunto de
// tabelas e buckets). Não contém regra de negócio nem nomes de produto no
// código do core-api.
type Manifest struct {
	Name    string               `json:"name"`
	Schema  string               `json:"schema,omitempty"`
	Tables  map[string]TableDef  `json:"tables"`
	Buckets map[string]BucketDef `json:"buckets,omitempty"`
}

// Registry é o manifesto validado em memória.
type Registry struct {
	Name    string
	Schema  string
	Tables  map[string]TableDef
	Buckets map[string]BucketDef
	// Columns é o catálogo do banco (tabela → coluna → tipo), preenchido pelo
	// caller depois de LoadTypes. Opcional: sem ele os avisos olham só o
	// manifesto; com ele, open_read/open_write é checado contra o catálogo.
	Columns map[string]map[string]string
}

var identRE = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func cols(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (t TableDef) can(list []string, col string) bool {
	for _, c := range list {
		if c == col {
			return true
		}
	}
	return false
}

// identityColumns nunca são gravadas pelo cliente: identificam o tenant, o
// autor ou o início do ciclo de vida. O servidor injeta tenant_id/user_id
// quando a coluna existe.
var identityColumns = map[string]bool{
	"tenant_id": true, "user_id": true, "created_by": true,
	"updated_by": true, "created_at": true,
}

// updateProtected inclui a PK: ela é imutável em PATCH/bulk. Role e updated_at
// podem ser gravados quando o manifesto libera (open_write/writable), porque
// são colunas de domínio em vários produtos.
var updateProtected = map[string]bool{
	"id": true, "tenant_id": true, "user_id": true, "created_by": true,
	"updated_by": true, "created_at": true,
}

func (t TableDef) CanRead(c string) bool {
	if t.OpenRead {
		return c != ""
	}
	return t.can(t.Readable, c)
}

// CanWrite vale para PATCH e DELETE (single e em massa): identidade e PK são
// sempre rejeitadas, independentemente de open_write.
func (t TableDef) CanWrite(c string) bool {
	if c == "" || updateProtected[c] {
		return false
	}
	if t.OpenWrite {
		return true
	}
	return t.can(t.Writable, c)
}

// CanWriteCreate vale para INSERT: a PK pode vir no corpo quando o manifesto a
// libera em writable ou usa open_write. As colunas de identidade continuam
// bloqueadas (o servidor injeta tenant_id/user_id).
func (t TableDef) CanWriteCreate(c string) bool {
	if c == "" || identityColumns[c] {
		return false
	}
	if c == t.PK {
		return t.OpenWrite || t.can(t.Writable, c)
	}
	return t.CanWrite(c)
}

// CanReadRole informa se o papel do JWT pode ler a tabela. Lista vazia = sim.
func (t TableDef) CanReadRole(role string) bool { return roleAllowed(t.ReadRoles, role) }

// CanWriteRole informa se o papel do JWT pode gravar na tabela.
func (t TableDef) CanWriteRole(role string) bool { return roleAllowed(t.WriteRoles, role) }

func roleAllowed(list []string, role string) bool {
	if len(list) == 0 {
		return true
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return false
	}
	return containsString(list, role)
}

func containsString(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func (t TableDef) CanFilter(c string) bool { return t.can(t.Filterable, c) }
func (t TableDef) CanOrder(c string) bool  { return t.can(t.Orderable, c) }

// sensitiveColumnHints são fragmentos de nome que, em tabela aberta, sugerem
// exposição de credenciais.
var sensitiveColumnHints = []string{
	"token", "secret", "password", "api_key", "apikey", "session",
	"private_key", "credential",
}

func sensitiveColumn(name string) bool {
	n := strings.ToLower(name)
	for _, hint := range sensitiveColumnHints {
		if strings.Contains(n, hint) {
			return true
		}
	}
	return false
}

// WarnSensitiveColumns avisa (sem falhar o boot) sobre tabelas open_read ou
// open_write que tenham colunas de credencial — no manifesto e, quando
// reg.Columns está preenchido, no catálogo do banco. open_* expõe o catálogo
// inteiro: uma coluna sensível ali é dado vazando por select/filtro. Feche a
// tabela com readable/writable ou aceite o risco explicitamente.
func WarnSensitiveColumns(reg *Registry, log *slog.Logger) {
	if reg == nil || log == nil {
		return
	}
	names := make([]string, 0, len(reg.Tables))
	for name := range reg.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		def := reg.Tables[name]
		if !def.OpenRead && !def.OpenWrite {
			continue
		}
		seen := map[string]bool{}
		var hits []string
		add := func(c string) {
			if c == "" || seen[c] || !sensitiveColumn(c) {
				return
			}
			seen[c] = true
			hits = append(hits, c)
		}
		lists := [][]string{def.Readable, def.Writable, def.Filterable, def.Orderable}
		if def.PK != "" {
			lists = append(lists, []string{def.PK})
		}
		for _, list := range lists {
			for _, c := range list {
				add(c)
			}
		}
		if catalog := reg.Columns[name]; catalog != nil {
			for c := range catalog {
				add(c)
			}
		}
		if len(hits) == 0 {
			continue
		}
		sort.Strings(hits)
		log.Warn("manifesto: coluna sensível em tabela aberta",
			"table", def.Schema+"."+name,
			"columns", strings.Join(hits, ","),
			"open_read", def.OpenRead,
			"open_write", def.OpenWrite,
		)
	}
}

// LoadManifest lê e valida o manifesto. Caminho vazio devolve um registry
// vazio (útil para subir só auth/admin, sem dados de produto).
func LoadManifest(path string) (*Registry, error) {
	if strings.TrimSpace(path) == "" {
		return &Registry{Schema: "public", Tables: map[string]TableDef{}, Buckets: map[string]BucketDef{}}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("manifesto %s: %w", path, err)
	}
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifesto %s: %w", path, err)
	}
	return NewRegistry(&m)
}

// NewRegistry valida nomes, schema, PKs e listas do manifesto.
func NewRegistry(m *Manifest) (*Registry, error) {
	schema := strings.TrimSpace(m.Schema)
	if schema == "" {
		schema = "public"
	}
	if !identRE.MatchString(schema) {
		return nil, fmt.Errorf("schema inválido: %q", schema)
	}
	tables := make(map[string]TableDef, len(m.Tables))
	for name, def := range m.Tables {
		if !identRE.MatchString(name) {
			return nil, fmt.Errorf("tabela inválida: %q", name)
		}
		if def.Schema == "" {
			def.Schema = schema
		} else if !identRE.MatchString(def.Schema) {
			return nil, fmt.Errorf("%s: schema inválido %q", name, def.Schema)
		}
		if def.PK == "" {
			return nil, fmt.Errorf("%s: pk é obrigatória", name)
		}
		if !def.OpenRead && len(def.Readable) == 0 {
			return nil, fmt.Errorf("%s: defina readable ou open_read", name)
		}
		for _, list := range [][]string{def.Readable, def.Writable, def.Filterable, def.Orderable} {
			for _, c := range list {
				if !identRE.MatchString(c) {
					return nil, fmt.Errorf("%s: coluna inválida %q", name, c)
				}
			}
		}
		for _, list := range [][]string{def.ReadRoles, def.WriteRoles} {
			for _, role := range list {
				if !validTenantRoles[role] {
					return nil, fmt.Errorf("%s: papel inválido %q (use owner, admin ou member)", name, role)
				}
			}
		}
		tables[name] = def
	}
	buckets := make(map[string]BucketDef, len(m.Buckets))
	for name, def := range m.Buckets {
		if !bucketRE.MatchString(name) {
			return nil, fmt.Errorf("bucket inválido: %q", name)
		}
		buckets[name] = def
	}
	return &Registry{Name: m.Name, Schema: schema, Tables: tables, Buckets: buckets}, nil
}

// Schemas devolve os schemas distintos usados pelo manifesto.
func (r *Registry) Schemas() []string {
	if len(r.Tables) == 0 {
		return []string{r.Schema}
	}
	seen := map[string]bool{}
	var out []string
	for _, def := range r.Tables {
		if !seen[def.Schema] {
			seen[def.Schema] = true
			out = append(out, def.Schema)
		}
	}
	return out
}
