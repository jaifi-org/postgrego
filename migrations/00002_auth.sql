-- +goose Up
-- =============================================================================
-- 00002 — Auth: identidades externas, state do OAuth e reset de senha
-- =============================================================================
-- Estas três tabelas são usadas pelo Go (core-api/internal/auth e
-- internal/api) e antes só existiam nas migrations do produto, quebrando o
-- clone limpo do template. Elas guardam segredos de curta duração (state PKCE,
-- hash de token de reset) e vínculos de identidade, então ficam FECHADAS:
-- nenhum grant para app_user; só service_role (BYPASSRLS) lê e escreve.
-- As listas de colunas espelham as consultas em internal/auth e internal/api.

CREATE TABLE IF NOT EXISTS core.user_identities (
    id               bigserial PRIMARY KEY,
    user_id          uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    provider         text NOT NULL,
    provider_user_id text NOT NULL,
    email            text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, provider_user_id)
);
CREATE INDEX IF NOT EXISTS user_identities_user_idx
    ON core.user_identities (user_id);

CREATE TABLE IF NOT EXISTS core.oauth_states (
    state         text PRIMARY KEY,
    provider      text NOT NULL,
    redirect_to   text,
    code_verifier text,
    expires_at    timestamptz NOT NULL,
    used_at       timestamptz
);
CREATE INDEX IF NOT EXISTS oauth_states_expires_idx
    ON core.oauth_states (expires_at);

CREATE TABLE IF NOT EXISTS core.password_resets (
    id         bigserial PRIMARY KEY,
    user_id    uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    token_hash text NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS password_resets_user_idx
    ON core.password_resets (user_id);
CREATE INDEX IF NOT EXISTS password_resets_expires_idx
    ON core.password_resets (expires_at);

-- RLS ligada e forçada: nem o dono (migrator) enxerga linhas sem BYPASSRLS.
ALTER TABLE core.user_identities ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.user_identities FORCE ROW LEVEL SECURITY;
ALTER TABLE core.oauth_states    ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.oauth_states    FORCE ROW LEVEL SECURITY;
ALTER TABLE core.password_resets ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.password_resets FORCE ROW LEVEL SECURITY;

-- Somente service_role. Nunca app_user (sem policy e sem grant = sem acesso).
GRANT SELECT, INSERT, UPDATE, DELETE ON core.user_identities TO service_role;
GRANT USAGE, SELECT ON SEQUENCE core.user_identities_id_seq TO service_role;
GRANT SELECT, INSERT, UPDATE, DELETE ON core.oauth_states TO service_role;
GRANT SELECT, INSERT, UPDATE, DELETE ON core.password_resets TO service_role;
GRANT USAGE, SELECT ON SEQUENCE core.password_resets_id_seq TO service_role;

-- Defesa em profundidade: se algum default privilege conceder app_user no
-- futuro, esta revogação mantém as tabelas de credencial fechadas.
REVOKE ALL ON core.user_identities FROM app_user;
REVOKE ALL ON core.oauth_states    FROM app_user;
REVOKE ALL ON core.password_resets FROM app_user;

-- +goose Down
DROP TABLE IF EXISTS core.password_resets CASCADE;
DROP TABLE IF EXISTS core.oauth_states    CASCADE;
DROP TABLE IF EXISTS core.user_identities CASCADE;
