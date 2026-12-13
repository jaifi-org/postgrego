-- +goose Up
-- =============================================================================
-- 00004 — Sessões do core-api: tenant no refresh token
-- =============================================================================
-- O access token carrega o tenant escolhido no login. O refresh precisa saber
-- para qual tenant emitir o próximo access token (usuários podem ter mais de
-- um vínculo). core.refresh_tokens é UNLOGGED e vazia no B3, então a coluna é
-- adicionada sem backfill.

ALTER TABLE core.refresh_tokens
  ADD COLUMN tenant_id uuid REFERENCES core.tenants(id) ON DELETE CASCADE;

CREATE INDEX refresh_tokens_tenant_idx ON core.refresh_tokens (tenant_id);

-- +goose Down
DROP INDEX IF EXISTS core.refresh_tokens_tenant_idx;
ALTER TABLE core.refresh_tokens DROP COLUMN IF EXISTS tenant_id;
