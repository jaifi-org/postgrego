-- +goose Up
-- =============================================================================
-- 00003 — Schema de exemplo (app): tenant, RLS, grants e NOTIFY para SSE
-- =============================================================================
-- Este schema é o EXEMPLO do template: mostra o contrato mínimo que toda
-- tabela de produto precisa cumprir (tenant_id, FORCE RLS, policy por
-- app.tenant_id, grants para app_user/service_role, updated_at e NOTIFY). O
-- produto pode renomear o schema e as tabelas; o formato do trigger não muda.

CREATE SCHEMA IF NOT EXISTS app AUTHORIZATION migrator;
GRANT USAGE ON SCHEMA app TO app_user, service_role;

CREATE TABLE IF NOT EXISTS app.items (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    name       text NOT NULL,
    status     text NOT NULL DEFAULT 'active'
               CHECK (status IN ('active', 'archived')),
    user_id    uuid REFERENCES core.users(id),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS items_tenant_created_idx
    ON app.items (tenant_id, created_at DESC);

ALTER TABLE app.items ENABLE ROW LEVEL SECURITY;
ALTER TABLE app.items FORCE ROW LEVEL SECURITY;

-- Tenant vem do GUC app.tenant_id (SET LOCAL por requisição no core-api).
DROP POLICY IF EXISTS items_tenant_isolation ON app.items;
CREATE POLICY items_tenant_isolation ON app.items
    FOR ALL TO app_user
    USING  (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

GRANT SELECT, INSERT, UPDATE, DELETE ON app.items TO app_user, service_role;

-- -----------------------------------------------------------------------------
-- NOTIFY genérico para SSE: {schema,table,op,id,tenant_id} no canal
-- postgrego_changes. O payload é mínimo (limite de 8 KB do pg_notify); o
-- core-api busca a linha e entrega só ao tenant do JWT.
-- -----------------------------------------------------------------------------
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION core.notify_change()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    rec jsonb;
    rid text;
    tid uuid;
BEGIN
    rec := CASE WHEN TG_OP = 'DELETE' THEN to_jsonb(OLD) ELSE to_jsonb(NEW) END;
    rid := rec->>'id';
    tid := NULLIF(rec->>'tenant_id', '')::uuid;
    IF rid IS NOT NULL AND tid IS NOT NULL THEN
        PERFORM pg_notify('postgrego_changes', jsonb_build_object(
            'schema', TG_TABLE_SCHEMA,
            'table', TG_TABLE_NAME,
            'op', TG_OP,
            'id', rid,
            'tenant_id', tid
        )::text);
    END IF;
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END $$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS items_notify_change ON app.items;
CREATE TRIGGER items_notify_change
    AFTER INSERT OR UPDATE OR DELETE ON app.items
    FOR EACH ROW EXECUTE FUNCTION core.notify_change();

DROP TRIGGER IF EXISTS items_touch_updated_at ON app.items;
CREATE TRIGGER items_touch_updated_at
    BEFORE UPDATE ON app.items
    FOR EACH ROW EXECUTE FUNCTION core.touch_updated_at();

-- +goose Down
DROP TRIGGER IF EXISTS items_touch_updated_at ON app.items;
DROP TRIGGER IF EXISTS items_notify_change ON app.items;
DROP TABLE IF EXISTS app.items;
DROP FUNCTION IF EXISTS core.notify_change();

-- Só remove o schema se ele estiver vazio: um produto pode ter outras tabelas
-- em app.* e o down do exemplo não pode apagá-las.
-- +goose StatementBegin
DO $$
BEGIN
    BEGIN
        DROP SCHEMA IF EXISTS app RESTRICT;
    EXCEPTION WHEN dependent_objects_still_exist THEN
        RAISE NOTICE 'schema app não está vazio; preservado pelo down de 00003';
    END;
END $$;
-- +goose StatementEnd
