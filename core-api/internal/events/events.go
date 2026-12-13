// Package events entrega mudanças do banco por SSE.
//
// Um único listener LISTEN/NOTIFY por processo; cada cliente recebe apenas os
// eventos do seu tenant. O trigger envia só {schema,table,op,id,tenant_id}
// (pg_notify tem limite de 8 KB); o hub busca a linha no banco, sempre
// filtrando por tenant_id e projetando apenas as colunas legíveis do manifesto.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const channel = "postgrego_changes"

var identRE = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

type notify struct {
	Schema   string `json:"schema"`
	Table    string `json:"table"`
	Op       string `json:"op"`
	ID       string `json:"id"`
	TenantID string `json:"tenant_id"`
}

type Wire struct {
	Schema    string          `json:"schema"`
	Table     string          `json:"table"`
	EventType string          `json:"eventType"`
	New       json.RawMessage `json:"new"`
	Old       json.RawMessage `json:"old"`
}

// TableInfo é o recorte do manifesto que o hub precisa para decidir se um
// evento pode ser propagado e quais colunas podem sair no payload.
//
// O hub não conhece o papel do assinante: a checagem de read_roles/write_roles
// continua sendo feita nas rotas de dados. Aqui o limite é o tenant (fronteira
// de isolamento) mais a lista de colunas legíveis.
type TableInfo struct {
	// TenantScoped: a tabela tem tenant_id e os eventos são isolados por ele.
	TenantScoped bool
	PK           string
	Readable     []string
	// OpenRead: todas as colunas da tabela são legíveis.
	OpenRead bool
	// NoSingle: PK composta; não há linha única para buscar por id.
	NoSingle bool
}

type Hub struct {
	Pool         *pgxpool.Pool
	Log          *slog.Logger
	PingInterval time.Duration
	// Resolver consulta o manifesto carregado (schema, tabela) -> definição.
	// Sem ele nenhum evento é propagado: fail-closed.
	Resolver func(schema, table string) (TableInfo, bool)

	mu     sync.Mutex
	nextID int64
	subs   map[int64]*subscription
}

type subscription struct {
	tenant string
	ch     chan []byte
}

func NewHub(pool *pgxpool.Pool, log *slog.Logger) *Hub {
	return &Hub{Pool: pool, Log: log, PingInterval: 20 * time.Second, subs: map[int64]*subscription{}}
}

func (h *Hub) Subscribe(tenant string) (<-chan []byte, func()) {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	sub := &subscription{tenant: tenant, ch: make(chan []byte, 64)}
	h.subs[id] = sub
	h.mu.Unlock()
	return sub.ch, func() {
		h.mu.Lock()
		delete(h.subs, id)
		h.mu.Unlock()
	}
}

func (h *Hub) broadcast(tenant string, body []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range h.subs {
		if sub.tenant != tenant {
			continue
		}
		select {
		case sub.ch <- body:
		default:
			// cliente lento: descarta o evento; UI recarrega por consulta
		}
	}
}

// Run mantém a conexão LISTEN e reconecta com backoff.
func (h *Hub) Run(ctx context.Context, dsn string) {
	for {
		if err := h.listen(ctx, dsn); err != nil && ctx.Err() == nil {
			h.Log.Error("events: listener", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (h *Hub) listen(ctx context.Context, dsn string) error {
	// DSN de pool não é aceita por conexão única (pgx.Connect).
	dsn = regexp.MustCompile(`\s*pool_max_conns=\S+`).ReplaceAllString(dsn, "")
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "listen "+channel); err != nil {
		return err
	}
	h.Log.Info("events: listener ativo", "channel", channel)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		h.handle(ctx, []byte(n.Payload))
	}
}

func (h *Hub) handle(ctx context.Context, payload []byte) {
	var n notify
	if err := json.Unmarshal(payload, &n); err != nil {
		h.Log.Warn("events: payload inválido", "err", err)
		return
	}
	if n.TenantID == "" || !identRE.MatchString(n.Schema) || !identRE.MatchString(n.Table) {
		return
	}
	if h.Resolver == nil {
		h.Log.Warn("events: hub sem resolvedor de manifesto; evento descartado",
			"table", n.Table)
		return
	}
	info, ok := h.Resolver(n.Schema, n.Table)
	if !ok {
		h.Log.Warn("events: tabela fora do manifesto; evento descartado",
			"schema", n.Schema, "table", n.Table)
		return
	}
	// Só tabela com tenant_id e linha única provam dono a partir de {id}.
	if !info.TenantScoped || info.NoSingle || info.PK == "" {
		h.Log.Warn("events: tabela sem isolamento por linha; evento descartado",
			"schema", n.Schema, "table", n.Table,
			"tenant_scoped", info.TenantScoped, "no_single", info.NoSingle)
		return
	}
	wire := Wire{Schema: n.Schema, Table: n.Table, EventType: n.Op}
	if n.Op == "DELETE" {
		wire.Old = json.RawMessage(fmt.Sprintf(`{"id":%q}`, n.ID))
	} else {
		sql, ok := selectSQL(info, n.Schema, n.Table)
		if !ok {
			// Sem coluna legível o payload sairia vazio ou completo; nos dois
			// casos é melhor não emitir nada.
			h.Log.Warn("events: tabela sem colunas legíveis; evento descartado",
				"schema", n.Schema, "table", n.Table)
			return
		}
		if h.Pool == nil {
			h.Log.Warn("events: hub sem pool; evento descartado", "table", n.Table)
			return
		}
		var raw []byte
		// O filtro por tenant_id é a fronteira de segurança: o id do NOTIFY
		// sozinho não prova que a linha pertence ao tenant do payload.
		if err := h.Pool.QueryRow(ctx, sql, n.ID, n.TenantID).Scan(&raw); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				h.Log.Warn("events: linha de outro tenant ou inexistente",
					"table", n.Table, "id", n.ID)
				return
			}
			h.Log.Warn("events: linha", "table", n.Table, "id", n.ID, "err", err)
			return
		}
		wire.New = raw
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return
	}
	h.broadcast(n.TenantID, body)
}

// selectSQL monta a consulta que busca a linha alterada já projetada nas
// colunas legíveis do manifesto. Retorna false quando a tabela não pode gerar
// evento seguro: sem tenant, sem linha única ou sem coluna legível.
func selectSQL(info TableInfo, schema, table string) (string, bool) {
	if !info.TenantScoped || info.NoSingle || info.PK == "" {
		return "", false
	}
	if !identRE.MatchString(schema) || !identRE.MatchString(table) || !identRE.MatchString(info.PK) {
		return "", false
	}
	target := pgx.Identifier{schema, table}.Sanitize()
	where := fmt.Sprintf("where %s = $1 and %s = $2",
		pgx.Identifier{info.PK}.Sanitize(), pgx.Identifier{"tenant_id"}.Sanitize())
	if info.OpenRead {
		// Catálogo aberto: toda coluna existente é legível.
		return fmt.Sprintf("select to_jsonb(t)::text from %s t %s", target, where), true
	}
	if len(info.Readable) == 0 {
		return "", false
	}
	pairs := make([]string, 0, 2*len(info.Readable))
	seen := make(map[string]bool, len(info.Readable))
	for _, col := range info.Readable {
		if !identRE.MatchString(col) {
			return "", false
		}
		if seen[col] {
			continue
		}
		seen[col] = true
		// O nome passou por identRE (minúsculas, sem aspas): literal seguro.
		pairs = append(pairs, "'"+col+"'", "t."+pgx.Identifier{col}.Sanitize())
	}
	if len(pairs) == 0 {
		return "", false
	}
	return fmt.Sprintf("select jsonb_build_object(%s)::text from %s t %s",
		strings.Join(pairs, ", "), target, where), true
}

// ServeSSE mantém a conexão aberta para um tenant.
func (h *Hub) ServeSSE(w http.ResponseWriter, r *http.Request, tenant string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream indisponível", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	renew := func() {
		// Renova o deadline a cada escrita; o WriteTimeout global continua
		// valendo para as rotas normais.
		if err := rc.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil &&
			!errors.Is(err, http.ErrNotSupported) && h.Log != nil {
			h.Log.Debug("events: SetWriteDeadline", "err", err)
		}
	}
	renew()
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()

	events, cancel := h.Subscribe(tenant)
	defer cancel()
	pingEvery := h.PingInterval
	if pingEvery <= 0 {
		pingEvery = 20 * time.Second
	}
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case body := <-events:
			renew()
			if _, err := fmt.Fprintf(w, "data: %s\n\n", body); err != nil {
				return
			}
			flusher.Flush()
		case <-ping.C:
			renew()
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
