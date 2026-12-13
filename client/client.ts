/**
 * Postgrego — cliente browser (arquivo copyable, sem dependências).
 *
 * Cobre o subconjunto comum de clientes de dados (auth, CRUD, storage):
 *   - auth: login/logout/refresh/me/onAuthStateChange
 *   - from(tabela): select/insert/update/upsert/delete + filtros + order/range
 *   - storage.from(bucket): upload/download/remove/getPublicUrl/createSignedUrl
 *
 * Diferenças deliberadas (RFC v3.1):
 *   - sem PostgREST livre: só as tabelas/colunas da allowlist do core-api;
 *   - sem RPC genérica: cada função vira endpoint Go explícito;
 *   - sem realtime por websocket: SSE será adicionado como `channel()` no-op
 *     até a fatia correspondente;
 *   - selects com relação embutida (ex.: `parent:items(name)`) são
 *     rejeitados com erro claro — use os endpoints explícitos.
 *
 * Uso:
 *   const supabase = createClient("https://app.example.com");
 *   await supabase.auth.signInWithPassword({ email, password });
 *   const { data } = await supabase.from("items").select("id,name").eq("active", true);
 */

export type PostgregoError = {
  message: string;
  code?: string;
  details?: string;
  hint?: string;
} | null;

export type User = {
  id: string;
  email: string;
  name?: string;
  avatar_url?: string | null;
  email_verified?: boolean;
  user_metadata: { name?: string };
};

export type Session = {
  access_token: string;
  refresh_token: string;
  token_type: "bearer";
  expires_in: number;
  expires_at: number; // unix seconds
  user: User;
  tenant: { id: string; name: string; role: string };
};

export type RpcRequest = {
  args: Record<string, unknown>;
  params: URLSearchParams;
  accessToken?: string;
};

/** Handler de RPC do produto (o core-api não expõe RPC genérica). */
export type RpcHandler = (
  fn: string,
  req: RpcRequest,
) => PromiseLike<{ data: unknown; error: PostgregoError }>;

export type PostgresChange = {
  schema: string;
  table: string;
  eventType: "INSERT" | "UPDATE" | "DELETE";
  new: Record<string, unknown> | null;
  old: Record<string, unknown> | null;
};

type ChangeHandler = {
  event: string;
  filter: Record<string, unknown>;
  cb: (change: PostgresChange) => void;
};

export type AuthChangeEvent =
  | "INITIAL_SESSION"
  | "SIGNED_IN"
  | "SIGNED_OUT"
  | "TOKEN_REFRESHED"
  | "USER_UPDATED";

type Result<T> = { data: T; error: PostgregoError };
type Row = Record<string, unknown>;

type FetchLike = typeof fetch;

export type ClientOptions = {
  /** chave usada no storage local (default: postgrego.auth) */
  storageKey?: string;
  fetch?: FetchLike;
  /**
   * Service key do backend. Quando presente, o cliente age como o servidor:
   * não usa sessão de usuário e envia X-Tenant-ID/X-User-ID.
   * NUNCA use no navegador.
   */
  serviceKey?: string;
  /** Tenant das chamadas de serviço. "*" = cross-tenant (backend confiável). */
  tenantId?: string;
  /** Autor das escritas de serviço (opcional). */
  userId?: string;
  /**
   * Token de usuário fixo (server functions que validam/agem em nome do
   * caller). Tem prioridade sobre a sessão local.
   */
  accessToken?: string;
  /** RPCs do produto (worker). Sem isso, rpc() falha com rpc_not_supported. */
  rpc?: RpcHandler;
};

const encPath = (p: string) => p.split("/").map(encodeURIComponent).join("/");

class Emitter {
  private listeners = new Set<(event: AuthChangeEvent, session: Session | null) => void>();
  subscribe(fn: (event: AuthChangeEvent, session: Session | null) => void) {
    this.listeners.add(fn);
    return { unsubscribe: () => this.listeners.delete(fn) };
  }
  emit(event: AuthChangeEvent, session: Session | null) {
    for (const fn of this.listeners) {
      try {
        fn(event, session);
      } catch {
        /* um listener não pode derrubar os outros */
      }
    }
  }
}

function toUser(raw: Record<string, unknown>): User {
  const name = (raw["name"] as string | undefined) ?? "";
  return {
    id: String(raw["id"]),
    email: String(raw["email"]),
    name,
    avatar_url: (raw["avatar_url"] as string | undefined) ?? null,
    email_verified: Boolean(raw["email_verified"]),
    user_metadata: { name },
  };
}

function toSession(raw: Record<string, unknown>): Session {
  const expiresIn = Number(raw["expires_in"] ?? 900);
  return {
    access_token: String(raw["access_token"]),
    refresh_token: String(raw["refresh_token"]),
    token_type: "bearer",
    expires_in: expiresIn,
    expires_at: Math.floor(Date.now() / 1000) + expiresIn,
    user: toUser(raw["user"] as Record<string, unknown>),
    tenant: raw["tenant"] as Session["tenant"],
  };
}

class AuthApi {
  private refreshing: Promise<Result<Session | null>> | null = null;

  constructor(private c: PostgregoClient) {}

  private get emitter() {
    return this.c.emitter;
  }

  private setSession(session: Session | null) {
    this.c.session = session;
    this.c.persist();
  }

  async signInWithPassword(input: { email: string; password: string }) {
    const r = await this.c.fetchJSON("/auth/login", {
      method: "POST",
      body: { email: input.email, password: input.password },
      auth: false,
    });
    if (r.error) return { data: { user: null, session: null }, error: r.error };
    const session = toSession(r.json as Record<string, unknown>);
    this.setSession(session);
    this.emitter.emit("SIGNED_IN", session);
    return { data: { user: session.user, session }, error: null };
  }

  async getSession(): Promise<Result<{ session: Session | null }>> {
    const s = this.c.session;
    if (!s) return { data: { session: null }, error: null };
    if (s.expires_at - 60 > Date.now() / 1000) return { data: { session: s }, error: null };
    const refreshed = await this.refreshSession();
    // Refresh pode falhar sem sessão: nunca dereferenciar data nulo.
    return { data: { session: refreshed.data?.session ?? null }, error: refreshed.error };
  }

  async refreshSession(): Promise<Result<{ session: Session | null }>> {
    if (this.refreshing) {
      const r = await this.refreshing;
      return { data: { session: r.data ?? null }, error: r.error };
    }
    const current = this.c.session;
    if (!current?.refresh_token) {
      return { data: { session: null }, error: null };
    }
    this.refreshing = (async () => {
      const r = await this.c.fetchJSON("/auth/refresh", {
        method: "POST",
        body: { refresh_token: current.refresh_token },
        auth: false,
      });
      if (r.error) {
        // Refresh inválido: sessão morreu (revogada/expirada).
        this.setSession(null);
        this.emitter.emit("SIGNED_OUT", null);
        return { data: null, error: r.error };
      }
      const session = toSession(r.json as Record<string, unknown>);
      this.setSession(session);
      this.emitter.emit("TOKEN_REFRESHED", session);
      return { data: session, error: null };
    })();
    try {
      const r = await this.refreshing;
      return { data: { session: r.data }, error: r.error };
    } finally {
      this.refreshing = null;
    }
  }

  async getUser(token?: string): Promise<Result<{ user: User | null }>> {
    if (!token) {
      const session = await this.getSession();
      if (!session.data.session && !this.c.accessToken) {
        return { data: { user: null }, error: null };
      }
    }
    const req: { method: string; asToken?: string } = { method: "GET" };
    if (token) req.asToken = token;
    const r = await this.c.fetchJSON("/auth/me", req);
    if (r.error) return { data: { user: null }, error: r.error };
    return {
      data: { user: toUser((r.json as Record<string, unknown>)["user"] as Record<string, unknown>) },
      error: null,
    };
  }

  async signOut() {
    const rt = this.c.session?.refresh_token;
    if (rt) {
      await this.c.fetchJSON("/auth/logout", {
        method: "POST",
        body: { refresh_token: rt },
        auth: false,
      });
    }
    this.setSession(null);
    this.emitter.emit("SIGNED_OUT", null);
    return { error: null };
  }

  onAuthStateChange(
    cb: (event: AuthChangeEvent, session: Session | null) => void,
  ): { data: { subscription: { unsubscribe: () => void } } } {
    const sub = this.emitter.subscribe(cb);
    queueMicrotask(() => cb("INITIAL_SESSION", this.c.session));
    return { data: { subscription: sub } };
  }

  /**
   * Troca de senha autenticada. O core-api exige a senha atual; a página de
   * recuperação por e-mail usa o fluxo de token (ainda não implementado).
   */
  async updateUser(input: { password: string; current_password?: string }) {
    if (!input.current_password) {
      return {
        data: { user: null },
        error: {
          message:
            "Troca de senha sem sessão autenticada requer o fluxo de recuperação por e-mail (pendente na migração).",
          code: "reset_flow_pending",
        },
      };
    }
    const r = await this.c.fetchJSON("/auth/password", {
      method: "POST",
      body: { current_password: input.current_password, new_password: input.password },
    });
    if (r.error) return { data: { user: null }, error: r.error };
    const me = await this.getUser();
    this.emitter.emit("USER_UPDATED", this.c.session);
    return me;
  }

  /**
   * Recuperação de senha: dispara o e-mail do fluxo /auth/forgot. A resposta é
   * sempre neutra no servidor (não revela se o e-mail existe).
   */
  async resetPasswordForEmail(email: string, _options?: { redirectTo?: string }) {
    const r = await this.c.fetchJSON("/auth/forgot", {
      method: "POST",
      body: { email },
      auth: false,
    });
    if (r.error) return { data: {}, error: r.error };
    return { data: {}, error: null };
  }

  signUp(input: { email: string; password: string }) {
    return Promise.resolve({
      data: { user: null, session: null },
      error: {
        message: `Cadastro público desabilitado no Postgrego (${input.email}). Crie o usuário pelo admin.`,
        code: "signup_disabled",
      } as PostgregoError,
    });
  }

  /**
   * Login federado: redireciona o navegador para a rota do servidor, que cria
   * state + PKCE e manda ao provedor. O retorno vai para a AppURL configurada
   * no core-api (redirectTo do shim é aceito, mas hoje não é honrado).
   * Só faz sentido no navegador: fora dele devolve a URL sem navegar.
   */
  signInWithOAuth(input: { provider?: "google"; redirectTo?: string } = {}) {
    const provider = input.provider ?? "google";
    if (provider !== "google") {
      return Promise.resolve({
        data: { provider, url: null as string | null },
        error: {
          message: `provider não suportado: ${provider}`,
          code: "oauth_provider_unsupported",
        } as PostgregoError,
      });
    }
    const url = `${this.c.url}/auth/oauth/google/start`;
    const w = typeof window === "undefined" ? undefined : window;
    if (!w) {
      return Promise.resolve({
        data: { provider, url },
        error: {
          message: "signInWithOAuth só funciona no navegador; abra a URL manualmente.",
          code: "browser_only",
        } as PostgregoError,
      });
    }
    w.location.assign(url);
    return Promise.resolve({ data: { provider, url }, error: null });
  }
}

class AdminApi {
  constructor(private c: PostgregoClient) {}

  private auth() {
    if (!this.c.serviceKey) {
      return { message: "admin exige serviceKey", code: "service_key_required" } as PostgregoError;
    }
    return null;
  }

  async createUser(input: Record<string, unknown> & { email: string }) {
    const err = this.auth();
    if (err) return { data: { user: null }, error: err };
    const r = await this.c.fetchJSON("/admin/users", { method: "POST", body: input });
    if (r.error) return { data: { user: null }, error: r.error };
    return { data: { user: toUser((r.json as Record<string, unknown>)["user"] as Record<string, unknown>) }, error: null };
  }

  async getUserById(id: string) {
    const err = this.auth();
    if (err) return { data: { user: null }, error: err };
    const r = await this.c.fetchJSON(`/admin/users/${encodeURIComponent(id)}`, { method: "GET" });
    if (r.error) return { data: { user: null }, error: r.error };
    const raw = (r.json as Record<string, unknown>)["user"] as Record<string, unknown>;
    return {
      data: {
        user: {
          ...toUser(raw),
          banned_until: (raw["banned_until"] as string | null) ?? null,
          last_sign_in_at: (raw["last_sign_in_at"] as string | null) ?? null,
        },
      },
      error: null,
    };
  }

  async updateUserById(id: string, input: Record<string, unknown>) {
    const err = this.auth();
    if (err) return { data: { user: null }, error: err };
    const r = await this.c.fetchJSON(`/admin/users/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: input,
    });
    if (r.error) return { data: { user: null }, error: r.error };
    return { data: { user: toUser((r.json as Record<string, unknown>)["user"] as Record<string, unknown>) }, error: null };
  }

  async deleteUser(id: string) {
    const err = this.auth();
    if (err) return { data: null, error: err };
    const r = await this.c.fetchRaw(`/admin/users/${encodeURIComponent(id)}`, { method: "DELETE" });
    return { data: null, error: r.error };
  }

  async listUsers(opts: { page?: number; perPage?: number; tenantId?: string } = {}) {
    const err = this.auth();
    if (err) return { data: { users: [], total: 0 }, error: err };
    const params = new URLSearchParams({
      page: String(opts.page ?? 1),
      perPage: String(opts.perPage ?? 50),
    });
    if (opts.tenantId) params.set("tenant_id", opts.tenantId);
    const r = await this.c.fetchJSON(`/admin/users?${params}`, { method: "GET" });
    if (r.error) return { data: { users: [], total: 0 }, error: r.error };
    const body = r.json as { users: Record<string, unknown>[]; total: number };
    return { data: { users: body.users.map(toUser), total: body.total }, error: null };
  }

  async listTenantUsers(
    tenantId: string,
    opts: { page?: number; perPage?: number } = {},
  ) {
    const err = this.auth();
    if (err) return { data: { users: [], total: 0 }, error: err };
    const params = new URLSearchParams({
      page: String(opts.page ?? 1),
      perPage: String(opts.perPage ?? 50),
    });
    const r = await this.c.fetchJSON(
      `/admin/tenants/${encodeURIComponent(tenantId)}/users?${params}`,
      { method: "GET" },
    );
    if (r.error) return { data: { users: [], total: 0 }, error: r.error };
    const body = r.json as { users: Record<string, unknown>[]; total: number };
    return { data: { users: body.users.map(toUser), total: body.total }, error: null };
  }
}

class StorageBucket {
  constructor(
    private c: PostgregoClient,
    private bucket: string,
  ) {}

  async upload(
    path: string,
    file: Blob | ArrayBuffer | Uint8Array,
    opts: { contentType?: string; upsert?: boolean } = {},
  ) {
    const type =
      opts.contentType ?? (file instanceof Blob ? file.type || "application/octet-stream" : "application/octet-stream");
    const r = await this.c.fetchRaw(`/api/files/${encPath(this.bucket)}/${encPath(path)}`, {
      method: "PUT",
      headers: { "Content-Type": type },
      body: file as BodyInit,
    });
    if (r.error) return { data: null, error: r.error };
    return {
      data: { path, id: (r.json as Row)?.["id"], fullPath: `${this.bucket}/${path}` },
      error: null,
    };
  }

  async download(path: string): Promise<Result<Blob | null>> {
    const r = await this.c.fetchRaw(`/api/files/${encPath(this.bucket)}/${encPath(path)}`, {
      method: "GET",
    });
    if (r.error) return { data: null, error: r.error };
    return { data: r.blob ?? null, error: null };
  }

  async remove(paths: string[]) {
    for (const p of paths) {
      const r = await this.c.fetchRaw(`/api/files/${encPath(this.bucket)}/${encPath(p)}`, {
        method: "DELETE",
      });
      if (r.error) return { data: null, error: r.error };
    }
    return { data: [], error: null };
  }

  getPublicUrl(path: string) {
    return {
      data: { publicUrl: `${this.c.url}/public/files/${encPath(this.bucket)}/${encPath(path)}` },
    };
  }

  async createSignedUrl(
    path: string,
    expiresIn = 60,
    opts: { download?: string | boolean } = {},
  ): Promise<Result<{ signedUrl: string } | null>> {
    const dl = opts.download ? "&download=1" : "";
    const r = await this.c.fetchJSON(
      `/api/files/sign/${encPath(this.bucket)}/${encPath(path)}?expires=${Math.max(1, Math.floor(expiresIn))}${dl}`,
      { method: "POST" },
    );
    if (r.error) return { data: null, error: r.error };
    return { data: { signedUrl: String((r.json as Row)["signedUrl"]) }, error: null };
  }

  async createSignedUrls(paths: string[], expiresIn = 60) {
    const out = await Promise.all(
      paths.map(async (path) => {
        const r = await this.createSignedUrl(path, expiresIn);
        return { path, signedUrl: r.data?.signedUrl ?? null, error: r.error };
      }),
    );
    const error = out.find((x) => x.error)?.error ?? null;
    return { data: out, error };
  }
}

type QueryOp = "select" | "insert" | "update" | "upsert" | "delete";

class QueryBuilder<T = Row> implements PromiseLike<{ data: T | T[] | null; error: PostgregoError; count: number | null; status: number }> {
  private op: QueryOp = "select";
  private payload: unknown;
  private onConflict: string | null = null;
  private ignoreDuplicates = false;
  private params = new URLSearchParams();
  private orders: string[] = [];
  private selectStr = "*";
  private wantsCount = false;
  private wantsRows = false;
  private mode: "many" | "single" | "maybeSingle" = "many";
  private head = false;
  /** Erro detectado na montagem (antes de qualquer request). */
  private fatalError: PostgregoError = null;

  constructor(
    private c: PostgregoClient,
    private table: string,
  ) {}

  select(columns = "*", opts: { count?: "exact" | "planned" | "estimated"; head?: boolean } = {}) {
    if (this.op === "select") this.selectStr = columns;
    else this.wantsRows = true;
    if (opts.count === "exact") this.wantsCount = true;
    if (opts.head === true) this.head = true;
    return this;
  }

  insert(values: unknown) {
    this.op = "insert";
    this.payload = values;
    return this;
  }

  update(values: unknown) {
    this.op = "update";
    this.payload = values;
    return this;
  }

  /**
   * Upsert exige `onConflict`: o core-api valida as colunas e nem toda tabela
   * tem `id`. Sem a coluna, o shim falha localmente em vez de adivinhar.
   */
  upsert(values: unknown, opts: { onConflict: string; ignoreDuplicates?: boolean }) {
    this.op = "upsert";
    this.payload = values;
    const onConflict = typeof opts?.onConflict === "string" ? opts.onConflict.trim() : "";
    if (!onConflict) {
      return this.reject("on_conflict_required", "on_conflict is required");
    }
    this.onConflict = onConflict;
    this.ignoreDuplicates = opts.ignoreDuplicates === true;
    return this;
  }

  delete() {
    this.op = "delete";
    return this;
  }

  private addFilter(col: string, op: string, value: string) {
    this.params.append(`${op}.${col}`, value);
    return this;
  }

  private reject(code: string, message: string) {
    this.fatalError = { message, code };
    return this;
  }

  eq(col: string, value: unknown) {
    return this.addFilter(col, "eq", String(value));
  }
  neq(col: string, value: unknown) {
    return this.addFilter(col, "neq", String(value));
  }
  gt(col: string, value: unknown) {
    return this.addFilter(col, "gt", String(value));
  }
  gte(col: string, value: unknown) {
    return this.addFilter(col, "gte", String(value));
  }
  lt(col: string, value: unknown) {
    return this.addFilter(col, "lt", String(value));
  }
  lte(col: string, value: unknown) {
    return this.addFilter(col, "lte", String(value));
  }
  like(col: string, value: string) {
    return this.addFilter(col, "like", value);
  }
  ilike(col: string, value: string) {
    return this.addFilter(col, "ilike", value);
  }
  is(col: string, value: null | boolean) {
    return this.addFilter(col, "is", value === null ? "null" : String(value));
  }
  in(col: string, values: readonly unknown[]) {
    return this.addFilter(col, "in", values.map(String).join(","));
  }
  contains(col: string, value: unknown) {
    return this.addFilter(col, "contains", JSON.stringify(value));
  }
  match(obj: Record<string, unknown>) {
    for (const [k, v] of Object.entries(obj)) this.eq(k, v);
    return this;
  }
  filter(col: string, op: string, value: unknown) {
    return this.addFilter(col, op, String(value));
  }
  /**
   * Negação só existe para os operadores que o core-api sabe inverter:
   * `eq` vira `neq` e `is null` vira `is notnull`. Qualquer outro operador
   * falha localmente — enviar `notin`/`notlike` (não suportados) ou reusar o
   * operador positivo inverteria o sentido do filtro em silêncio.
   */
  not(col: string, op: string, value: unknown) {
    if (op === "is" && value === null) return this.addFilter(col, "is", "notnull");
    if (op === "eq") return this.neq(col, value);
    return this.reject(
      "not_unsupported",
      `not(${op}) não é suportado pelo core-api: use eq (neq) ou is null (is notnull).`,
    );
  }
  or(expr: string) {
    this.params.set("or", expr);
    return this;
  }
  order(col: string, opts: { ascending?: boolean; nullsFirst?: boolean } = {}) {
    const dir = opts.ascending === false ? "desc" : "asc";
    const nulls = opts.nullsFirst === undefined ? "" : opts.nullsFirst ? ".nullsfirst" : ".nullslast";
    this.orders.push(`${col}.${dir}${nulls}`);
    return this;
  }
  limit(n: number) {
    this.params.set("limit", String(n));
    return this;
  }
  range(from: number, to: number) {
    this.params.set("offset", String(from));
    this.params.set("limit", String(to - from + 1));
    return this;
  }
  single() {
    this.mode = "single";
    return this;
  }
  maybeSingle() {
    this.mode = "maybeSingle";
    return this;
  }

  private path() {
    const base = `/api/data/${encPath(this.table)}`;
    for (const o of this.orders) this.params.append("order", o);
    if (this.op === "select") {
      this.params.set("select", this.selectStr);
      if (this.wantsCount) this.params.set("count", "exact");
      if (this.head) this.params.set("head", "true");
    }
    if (this.op === "upsert" && this.onConflict) this.params.set("on_conflict", this.onConflict);
    if (this.op === "upsert" && this.ignoreDuplicates) this.params.set("ignore_duplicates", "true");
    // Update/delete sem filtro NÃO ganha all=true automaticamente: o pedido
    // chega ao servidor e ele responde 400 filter_required.
    const qs = this.params.toString();
    return qs ? `${base}?${qs}` : base;
  }

  async execute() {
    if (this.fatalError) {
      return { data: null, error: this.fatalError, count: null, status: 0 };
    }
    let r: Awaited<ReturnType<PostgregoClient["fetchRaw"]>>;
    switch (this.op) {
      case "select":
        r = await this.c.fetchRaw(this.path(), { method: "GET" });
        break;
      case "insert":
      case "upsert":
        r = await this.c.fetchJSON(this.path(), { method: "POST", body: this.payload });
        break;
      case "update":
        r = await this.c.fetchJSON(this.path(), { method: "PATCH", body: this.payload });
        break;
      case "delete":
        r = await this.c.fetchRaw(this.path(), { method: "DELETE" });
        break;
    }

    const countHeader = r.res?.headers.get("X-Total-Count");
    const count = countHeader ? Number(countHeader) : null;
    if (r.error) {
      return { data: null, error: r.error, count, status: r.status };
    }

    let data = r.json as T | T[] | null;
    if (this.mode !== "many") {
      const arr = Array.isArray(data) ? (data as T[]) : data == null ? [] : [data as T];
      if (arr.length > 1) {
        return {
          data: null,
          error: {
            message: `Esperava 1 registro em ${this.table}, vieram ${arr.length}.`,
            code: "PGRST116",
          },
          count,
          status: r.status,
        };
      }
      if (arr.length === 0 && this.mode === "single") {
        return {
          data: null,
          error: { message: `Nenhum registro em ${this.table}.`, code: "PGRST116" },
          count,
          status: r.status,
        };
      }
      data = (arr[0] ?? null) as T | null;
    }
    if (this.op === "delete" || this.head) data = null;
    return { data, error: null, count, status: r.status };
  }

  then<R1 = { data: T | T[] | null; error: PostgregoError; count: number | null; status: number }, R2 = never>(
    onfulfilled?: ((value: { data: T | T[] | null; error: PostgregoError; count: number | null; status: number }) => R1 | PromiseLike<R1>) | null,
    onrejected?: ((reason: unknown) => R2 | PromiseLike<R2>) | null,
  ): PromiseLike<R1 | R2> {
    return this.execute().then(onfulfilled, onrejected);
  }
}

type RpcResult = { data: unknown; error: PostgregoError };

/** Canal de mudanças via SSE no core-api (substitui o Realtime do Supabase). */
class RealtimeChannel {
  private handlers: ChangeHandler[] = [];
  private abort: AbortController | null = null;
  private closed = false;
  private statusCb: ((status: string) => void) | undefined;

  constructor(
    private client: PostgregoClient,
    readonly name: string,
  ) {}

  on(event: string, filter: Record<string, unknown>, cb: (change: PostgresChange) => void) {
    this.handlers.push({ event, filter, cb });
    return this;
  }

  subscribe(cb?: (status: string) => void) {
    this.statusCb = cb;
    void this.open();
    return this;
  }

  unsubscribe() {
    this.closed = true;
    this.abort?.abort();
    this.statusCb?.("CLOSED");
    return Promise.resolve("ok");
  }

  private dispatch(payload: Omit<PostgresChange, "schema"> & { schema?: string }) {
    for (const h of this.handlers) {
      const table = h.filter["table"];
      if (typeof table === "string" && table !== payload.table) continue;
      const wantEvent = typeof h.filter["event"] === "string" ? String(h.filter["event"]) : "*";
      if (wantEvent !== "*" && wantEvent !== payload.eventType) continue;
      const rawFilter = h.filter["filter"];
      if (typeof rawFilter === "string" && !matchesFilter(rawFilter, payload)) continue;
      h.cb({
        schema: payload.schema ?? "public",
        table: payload.table,
        eventType: payload.eventType,
        new: payload.new,
        old: payload.old,
      });
    }
  }

  private async open() {
    while (!this.closed) {
      const token = this.client.realtimeToken;
      if (!token) {
        this.statusCb?.("CLOSED");
        return;
      }
      this.abort = new AbortController();
      try {
        const res = await fetch(`${this.client.url}/events`, {
          headers: { Authorization: `Bearer ${token}`, Accept: "text/event-stream" },
          signal: this.abort.signal,
        });
        if (res.status === 401) {
          const refreshed = await this.client.auth.refreshSession();
          if (refreshed.data.session) continue;
        }
        if (!res.ok || !res.body) {
          this.statusCb?.("CHANNEL_ERROR");
        } else {
          this.statusCb?.("SUBSCRIBED");
          const reader = res.body.getReader();
          const decoder = new TextDecoder();
          let buffer = "";
          while (!this.closed) {
            const { value, done } = await reader.read();
            if (done) break;
            buffer += decoder.decode(value, { stream: true });
            let idx = buffer.indexOf("\n\n");
            while (idx >= 0) {
              const frame = buffer.slice(0, idx);
              buffer = buffer.slice(idx + 2);
              for (const line of frame.split("\n")) {
                if (!line.startsWith("data: ")) continue;
                try {
                  const data = JSON.parse(line.slice(6)) as {
                    schema: string;
                    table: string;
                    eventType: "INSERT" | "UPDATE" | "DELETE";
                    new: Record<string, unknown> | null;
                    old: Record<string, unknown> | null;
                  };
                  this.dispatch(data);
                } catch {
                  /* frame inválido */
                }
              }
              idx = buffer.indexOf("\n\n");
            }
          }
        }
      } catch {
        if (this.closed) return;
      }
      if (this.closed) return;
      this.statusCb?.("CHANNEL_ERROR");
      await new Promise((r) => setTimeout(r, 3000));
    }
  }
}

function matchesFilter(filter: string, payload: { new: Record<string, unknown> | null; old: Record<string, unknown> | null }) {
  const [key, op, value] = filter.split("=");
  if (!key || op !== "eq") return true;
  const row = payload.new ?? payload.old;
  return row ? String(row[key] ?? "") === value : false;
}

/** RPC genérica é proibida (RFC v3.1): o produto expõe endpoints próprios. */
class RpcCall implements PromiseLike<RpcResult> {
  private params = new URLSearchParams();
  constructor(
    private client: PostgregoClient,
    private fn: string,
    private args: Record<string, unknown> = {},
  ) {}
  range(from: number, to: number) {
    this.params.set("offset", String(from));
    this.params.set("limit", String(to - from + 1));
    return this;
  }
  limit(n: number) {
    this.params.set("limit", String(n));
    return this;
  }
  order() {
    return this;
  }
  single() {
    return this;
  }
  maybeSingle() {
    return this;
  }
  then<R1 = RpcResult, R2 = never>(
    onfulfilled?: ((value: RpcResult) => R1 | PromiseLike<R1>) | null,
    onrejected?: ((reason: unknown) => R2 | PromiseLike<R2>) | null,
  ): PromiseLike<R1 | R2> {
    if (this.client.rpcHandler) {
      const req: RpcRequest = { args: this.args, params: this.params };
      const token = this.client.rpcToken;
      if (token) req.accessToken = token;
      return Promise.resolve(this.client.rpcHandler(this.fn, req)).then(onfulfilled, onrejected);
    }
    return Promise.resolve({
      data: null,
      error: {
        message: `RPC "${this.fn}" não faz parte do core-api; use o endpoint do produto.`,
        code: "rpc_not_supported",
      } as PostgregoError,
    }).then(onfulfilled, onrejected);
  }
}

export class PostgregoClient {
  readonly auth: AuthApi;
  readonly admin: AdminApi;
  readonly emitter = new Emitter();
  private realtimeAuth: string | undefined;

  readonly realtime = {
    setAuth: (token?: string) => {
      this.realtimeAuth = token;
    },
    connect: () => {},
    disconnect: () => {},
  };
  session: Session | null = null;

  constructor(
    public readonly url: string,
    private opts: ClientOptions = {},
  ) {
    this.url = url.replace(/\/+$/, "");
    this.session = this.readStorage();
    this.auth = new AuthApi(this);
    this.admin = new AdminApi(this);
  }

  get storage() {
    return { from: (bucket: string) => new StorageBucket(this, bucket) };
  }

  from<T = Row>(table: string) {
    return new QueryBuilder<T>(this, table);
  }

  /** RPCs genéricas foram cortadas: cada função vira endpoint explícito. */
  rpc(fn: string, args?: Record<string, unknown>): RpcCall {
    return new RpcCall(this, fn, args);
  }

  /** Canal de mudanças via SSE do core-api. */
  channel(name: string) {
    return new RealtimeChannel(this, name);
  }

  removeChannel(channel: RealtimeChannel) {
    return channel.unsubscribe();
  }

  get serviceKey() {
    return this.opts.serviceKey;
  }

  get rpcHandler(): RpcHandler | undefined {
    return this.opts.rpc;
  }

  get rpcToken(): string | undefined {
    return this.session?.access_token ?? this.opts.accessToken ?? this.opts.serviceKey;
  }

  get accessToken(): string | undefined {
    return this.opts.accessToken;
  }

  get realtimeToken(): string | undefined {
    return this.realtimeAuth ?? this.rpcToken;
  }

  private get fetcher(): FetchLike {
    return this.opts.fetch ?? globalThis.fetch.bind(globalThis);
  }

  private get storageKey() {
    return this.opts.storageKey ?? "postgrego.auth";
  }

  private readStorage(): Session | null {
    try {
      const raw = globalThis.localStorage?.getItem(this.storageKey);
      return raw ? (JSON.parse(raw) as Session) : null;
    } catch {
      return null;
    }
  }

  persist() {
    try {
      if (this.session) globalThis.localStorage?.setItem(this.storageKey, JSON.stringify(this.session));
      else globalThis.localStorage?.removeItem(this.storageKey);
    } catch {
      /* modo privado/quota: mantém só em memória */
    }
  }

  private async withAuth(init: RequestInit, auth: boolean) {
    const headers = new Headers(init.headers);
    const asToken = (init as { asToken?: string }).asToken;
    if (asToken) {
      headers.set("Authorization", `Bearer ${asToken}`);
      return headers;
    }
    if (this.opts.serviceKey) {
      headers.set("Authorization", `Bearer ${this.opts.serviceKey}`);
      if (this.opts.tenantId) headers.set("X-Tenant-ID", this.opts.tenantId);
      if (this.opts.userId) headers.set("X-User-ID", this.opts.userId);
      return headers;
    }
    if (auth && this.session) headers.set("Authorization", `Bearer ${this.session.access_token}`);
    if (auth && this.opts.accessToken) headers.set("Authorization", `Bearer ${this.opts.accessToken}`);
    return headers;
  }

  /**
   * Requisição crua com retry único de refresh em 401. Devolve corpo JSON e/ou
   * Blob conforme o content-type, sem lançar exceção.
   */
  async fetchRaw(
    path: string,
    init: (Omit<RequestInit, "body"> & { body?: BodyInit; auth?: boolean; asToken?: string }) = {},
  ): Promise<{
    res?: Response;
    json?: unknown;
    blob?: Blob;
    error: PostgregoError;
    status: number;
  }> {
    const auth = init.auth !== false;
    const doFetch = async () => {
      const headers = await this.withAuth(init, auth);
      return this.fetcher(`${this.url}${path}`, { ...init, headers });
    };
    let res: Response;
    try {
      res = await doFetch();
      if (res.status === 401 && auth) {
        const refreshed = await this.auth.refreshSession();
        if (refreshed.data.session) res = await doFetch();
      }
    } catch (e) {
      return {
        error: { message: e instanceof Error ? e.message : "falha de rede", code: "network" },
        status: 0,
      };
    }

    const ct = res.headers.get("Content-Type") ?? "";
    if (!res.ok) {
      let message = `HTTP ${res.status}`;
      let code = "";
      try {
        const body = (await res.json()) as { error?: string; code?: string };
        message = body.error ?? message;
        code = body.code ?? "";
      } catch {
        /* corpo não-JSON */
      }
      const err: PostgregoError = { message };
      if (code) err.code = code;
      return { res, error: err, status: res.status };
    }
    if (res.status === 204) return { res, json: null, error: null, status: res.status };
    if (ct.includes("application/json")) {
      try {
        return { res, json: await res.json(), error: null, status: res.status };
      } catch {
        return { res, json: null, error: null, status: res.status };
      }
    }
    return { res, blob: await res.blob(), error: null, status: res.status };
  }

  async fetchJSON(
    path: string,
    init: (Omit<RequestInit, "body"> & { body?: unknown; auth?: boolean; asToken?: string }) = {},
  ) {
    const { body, ...rest } = init;
    const headers = new Headers(rest.headers);
    headers.set("Content-Type", "application/json");
    const raw: Omit<RequestInit, "body"> & { body?: BodyInit; auth?: boolean; asToken?: string } = {
      ...rest,
      headers,
    };
    if (body !== undefined) raw.body = JSON.stringify(body);
    return this.fetchRaw(path, raw);
  }
}

export function createClient(url: string, opts?: ClientOptions) {
  return new PostgregoClient(url, opts);
}

export default createClient;
