-- +goose Up
-- =============================================================================
-- 00001 — Núcleo (core): usuários, tenants, arquivos, chaves, outbox, auditoria
-- Postgrego RFC v3.1 — blocos A1/A3/B7/B12/B14/B15
-- =============================================================================

-- -----------------------------------------------------------------------------
-- Tipos
-- -----------------------------------------------------------------------------
CREATE TYPE core.tenant_role AS ENUM ('owner', 'admin', 'member');

-- -----------------------------------------------------------------------------
-- Usuários e tenants
-- -----------------------------------------------------------------------------
CREATE TABLE core.users (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email           extensions.citext NOT NULL UNIQUE,
    password_hash   text,                       -- NULL para login só OAuth
    email_verified  boolean NOT NULL DEFAULT false,
    name            text,
    avatar_url      text,
    last_sign_in_at timestamptz,
    disabled_at     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE core.tenants (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug       extensions.citext NOT NULL UNIQUE,
    name       text NOT NULL,
    plan       text NOT NULL DEFAULT 'free',
    status     text NOT NULL DEFAULT 'active'
               CHECK (status IN ('active', 'paused', 'canceled', 'archived')),
    settings   jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE core.tenant_members (
    tenant_id  uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    role       core.tenant_role NOT NULL DEFAULT 'member',
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id)
);
CREATE INDEX tenant_members_user_idx ON core.tenant_members (user_id);

-- -----------------------------------------------------------------------------
-- Sessão (UNLOGGED: crash bruto exige novo login — trade-off aceito na RFC)
-- -----------------------------------------------------------------------------
CREATE UNLOGGED TABLE core.refresh_tokens (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    family_id   uuid NOT NULL,
    token_hash  bytea NOT NULL UNIQUE,
    used_at     timestamptz,
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX refresh_tokens_user_idx   ON core.refresh_tokens (user_id);
CREATE INDEX refresh_tokens_family_idx ON core.refresh_tokens (family_id);

CREATE UNLOGGED TABLE core.auth_tokens (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('email_verify', 'password_reset', 'invite')),
    token_hash bytea NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- -----------------------------------------------------------------------------
-- Arquivos (BlobStore): metadados; bytes ficam em /data/storage
-- -----------------------------------------------------------------------------
CREATE TABLE core.files (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    bucket      text NOT NULL,
    path        text NOT NULL,
    mime_type   text,
    size_bytes  bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    sha256      bytea,
    public      boolean NOT NULL DEFAULT false,
    created_by  uuid REFERENCES core.users(id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    deleted_at  timestamptz,
    UNIQUE (bucket, path)
);
CREATE INDEX files_tenant_idx ON core.files (tenant_id) WHERE deleted_at IS NULL;

-- -----------------------------------------------------------------------------
-- Chaves de API (n8n/integrações): prefixo indexado + hash SHA-256
-- -----------------------------------------------------------------------------
CREATE TABLE core.api_keys (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    name            text NOT NULL,
    prefix          text NOT NULL UNIQUE,
    key_hash        bytea NOT NULL,
    role            core.tenant_role NOT NULL DEFAULT 'member',
    scopes          text[] NOT NULL DEFAULT '{}',
    service_user_id uuid REFERENCES core.users(id),
    created_by      uuid REFERENCES core.users(id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz,
    last_used_at    timestamptz,
    revoked_at      timestamptz
);
CREATE INDEX api_keys_tenant_idx ON core.api_keys (tenant_id) WHERE revoked_at IS NULL;

-- -----------------------------------------------------------------------------
-- Idempotência (in_progress na mesma transação + cache de resposta)
-- -----------------------------------------------------------------------------
CREATE TABLE core.idempotency_keys (
    tenant_id      uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    key            text NOT NULL,
    method         text NOT NULL,
    path           text NOT NULL,
    status         text NOT NULL DEFAULT 'in_progress'
                   CHECK (status IN ('in_progress', 'completed')),
    response_status integer,
    response_body  jsonb,
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL DEFAULT now() + interval '24 hours',
    PRIMARY KEY (tenant_id, key)
);

-- -----------------------------------------------------------------------------
-- Outbox transacional → drainer → river
-- -----------------------------------------------------------------------------
CREATE TABLE core.outbox (
    id          bigserial PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    topic       text NOT NULL,
    payload     jsonb NOT NULL,
    available_at timestamptz NOT NULL DEFAULT now(),
    attempts    integer NOT NULL DEFAULT 0,
    locked_by   text,
    locked_until timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX outbox_ready_idx ON core.outbox (available_at) WHERE locked_until IS NULL;

-- -----------------------------------------------------------------------------
-- Segredos por tenant (AES-GCM na aplicação; chave mestra em /run/secrets)
-- -----------------------------------------------------------------------------
CREATE TABLE core.tenant_secrets (
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    name        text NOT NULL,
    ciphertext  bytea NOT NULL,
    key_version integer NOT NULL DEFAULT 1,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, name)
);

-- -----------------------------------------------------------------------------
-- Auditoria particionada por mês (LGPD: user_id pseudonimizado)
-- -----------------------------------------------------------------------------
CREATE TABLE core.audit_logs (
    id         bigserial,
    tenant_id  uuid NOT NULL,
    user_id    uuid,
    action     text NOT NULL,
    entity     text,
    entity_id  text,
    ip         inet,
    metadata   jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);

-- +goose StatementBegin
DO $$
DECLARE
    d date := '2026-12-01';
BEGIN
    WHILE d < '2028-01-01' LOOP
        EXECUTE format(
            'CREATE TABLE core.audit_logs_%s PARTITION OF core.audit_logs FOR VALUES FROM (%L) TO (%L)',
            to_char(d, 'YYYY_MM'), d, d + interval '1 month');
        d := d + interval '1 month';
    END LOOP;
END $$;
-- +goose StatementEnd

CREATE INDEX audit_logs_tenant_time_idx ON core.audit_logs (tenant_id, created_at DESC);

-- -----------------------------------------------------------------------------
-- updated_at automático
-- -----------------------------------------------------------------------------
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION core.touch_updated_at()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = ''
AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER users_touch      BEFORE UPDATE ON core.users          FOR EACH ROW EXECUTE FUNCTION core.touch_updated_at();
CREATE TRIGGER tenants_touch    BEFORE UPDATE ON core.tenants        FOR EACH ROW EXECUTE FUNCTION core.touch_updated_at();
CREATE TRIGGER secrets_touch    BEFORE UPDATE ON core.tenant_secrets FOR EACH ROW EXECUTE FUNCTION core.touch_updated_at();

-- -----------------------------------------------------------------------------
-- RLS: core é fechado por padrão; app_user só no que a RFC permite
-- -----------------------------------------------------------------------------
-- +goose StatementBegin
DO $$
DECLARE t regclass;
BEGIN
    FOR t IN
        SELECT c.oid::regclass FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'core' AND c.relkind = 'r' AND NOT c.relispartition
    LOOP
        EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %s FORCE ROW LEVEL SECURITY', t);
    END LOOP;
END $$;
-- +goose StatementEnd

GRANT USAGE ON SCHEMA core TO app_user;

-- Enfileiramento atômico na transação de negócio (app_user) — RFC A1.
GRANT INSERT ON core.outbox TO app_user;
GRANT USAGE, SELECT ON SEQUENCE core.outbox_id_seq TO app_user;
CREATE POLICY outbox_app_insert ON core.outbox
    FOR INSERT TO app_user
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- Leitura filtrada de metadados de arquivo (RFC B14).
GRANT SELECT ON core.files TO app_user;
CREATE POLICY files_app_select ON core.files
    FOR SELECT TO app_user
    USING (
        deleted_at IS NULL
        AND tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
    );

-- +goose Down
DROP TABLE IF EXISTS core.audit_logs CASCADE;
DROP TABLE IF EXISTS core.tenant_secrets CASCADE;
DROP TABLE IF EXISTS core.outbox CASCADE;
DROP TABLE IF EXISTS core.idempotency_keys CASCADE;
DROP TABLE IF EXISTS core.api_keys CASCADE;
DROP TABLE IF EXISTS core.files CASCADE;
DROP TABLE IF EXISTS core.auth_tokens CASCADE;
DROP TABLE IF EXISTS core.refresh_tokens CASCADE;
DROP TABLE IF EXISTS core.tenant_members CASCADE;
DROP TABLE IF EXISTS core.tenants CASCADE;
DROP TABLE IF EXISTS core.users CASCADE;
DROP FUNCTION IF EXISTS core.touch_updated_at() CASCADE;
DROP TYPE IF EXISTS core.tenant_role;
