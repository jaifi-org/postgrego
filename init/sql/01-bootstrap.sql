-- =============================================================================
-- Postgrego — bootstrap de cluster (RFC v3.1, blocos A1/A3/A5/B8)
-- Executado uma única vez, como superusuário, antes de qualquer migration.
-- =============================================================================
\set ON_ERROR_STOP on

-- -----------------------------------------------------------------------------
-- 1. Roles
-- -----------------------------------------------------------------------------
-- migrator: dono das tabelas, BYPASSRLS, sem timeouts curtos.
-- app_user: nunca dono, nunca BYPASSRLS, timeouts curtos.
-- service_role: acesso restrito a core/river (drainer, login, provisionamento).
-- backup_role: pg_dump sob FORCE RLS sem omitir linhas.
CREATE ROLE migrator     LOGIN PASSWORD :'migrator_pw' BYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE ROLE app_user     LOGIN PASSWORD :'app_pw'      NOBYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE ROLE service_role LOGIN PASSWORD :'service_pw'  BYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE ROLE backup_role  LOGIN PASSWORD :'backup_pw'   BYPASSRLS NOCREATEDB NOCREATEROLE;

GRANT pg_read_all_data TO backup_role;

-- -----------------------------------------------------------------------------
-- 2. Schemas
-- -----------------------------------------------------------------------------
CREATE SCHEMA IF NOT EXISTS core       AUTHORIZATION migrator;
CREATE SCHEMA IF NOT EXISTS river      AUTHORIZATION migrator;
CREATE SCHEMA IF NOT EXISTS extensions AUTHORIZATION postgres;

-- O migrator é dono dos schemas do produto e precisa criar novos schemas.
DO $$
BEGIN
  EXECUTE format('GRANT CREATE ON DATABASE %I TO migrator', current_database());
END $$;

ALTER SCHEMA public OWNER TO migrator;

REVOKE ALL   ON SCHEMA public FROM PUBLIC;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;

GRANT USAGE, CREATE ON SCHEMA public     TO migrator;
GRANT USAGE         ON SCHEMA public     TO app_user, service_role, backup_role;
GRANT USAGE         ON SCHEMA core       TO migrator, service_role, backup_role;
GRANT USAGE         ON SCHEMA river      TO migrator, service_role;
GRANT USAGE         ON SCHEMA extensions TO migrator, app_user, service_role, backup_role;

-- -----------------------------------------------------------------------------
-- 3. Extensões
-- -----------------------------------------------------------------------------
CREATE EXTENSION IF NOT EXISTS pg_stat_statements SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS pgcrypto           SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS pg_trgm            SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS unaccent           SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS citext             SCHEMA extensions;

-- -----------------------------------------------------------------------------
-- 4. Privilégios padrão (objetos futuros criados por migrator)
-- -----------------------------------------------------------------------------
-- public: app_user pode operar; RLS é quem limita (FORCE RLS em toda tabela).
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_user;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA public
  GRANT USAGE, SELECT ON SEQUENCES TO app_user;

-- service_role: backend confiável cross-tenant (BYPASSRLS) para rotinas de
-- plataforma, jobs e operações administrativas.
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO service_role;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA public
  GRANT USAGE, SELECT ON SEQUENCES TO service_role;

-- core: sem grants padrão para app_user (concessões granulares por tabela).
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA core
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO service_role;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA core
  GRANT USAGE, SELECT ON SEQUENCES TO service_role;

-- river: somente service_role e migrator.
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA river
  GRANT ALL ON TABLES TO service_role;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator IN SCHEMA river
  GRANT ALL ON SEQUENCES TO service_role;

-- -----------------------------------------------------------------------------
-- 5. Timeouts por role (RFC A5)
-- -----------------------------------------------------------------------------
ALTER ROLE app_user     SET statement_timeout = '5s';
ALTER ROLE app_user     SET idle_in_transaction_session_timeout = '10s';
ALTER ROLE app_user     SET lock_timeout = '2s';
ALTER ROLE app_user     SET search_path = public;

ALTER ROLE service_role SET statement_timeout = '15s';
ALTER ROLE service_role SET idle_in_transaction_session_timeout = '30s';
ALTER ROLE service_role SET search_path = core, public, river;

ALTER ROLE migrator     SET statement_timeout = '0';
ALTER ROLE migrator     SET idle_in_transaction_session_timeout = '0';
ALTER ROLE migrator     SET lock_timeout = '5s';
ALTER ROLE migrator     SET search_path = public, core, river;

ALTER ROLE backup_role  SET statement_timeout = '0';
ALTER ROLE backup_role  SET idle_in_transaction_session_timeout = '0';

-- -----------------------------------------------------------------------------
-- 6. Banco
-- -----------------------------------------------------------------------------
REVOKE ALL ON DATABASE postgres FROM PUBLIC;
GRANT CONNECT ON DATABASE postgres TO migrator, app_user, service_role, backup_role;

-- Fuso do banco acompanha o container (TZ/POSTGREGO_TZ no docker-compose.yml).
-- Definir aqui o valor corrente evita deixar um fuso fixo no template: o
-- setting por banco tem precedência sobre o default do servidor.
DO $$
BEGIN
  EXECUTE format('ALTER DATABASE %I SET timezone = %L',
                 current_database(), current_setting('TimeZone'));
END $$;
ALTER DATABASE postgres SET search_path = public, core, extensions;
