-- +goose Up
-- Partição DEFAULT para core.audit_logs.
--
-- A migration 00001 cria partições mensais até 2027-12. Sem uma partição
-- DEFAULT, qualquer INSERT depois desse horizonte falha. A DEFAULT garante que
-- a auditoria continue funcionando; a operação pode criar partições mensais
-- depois e mover as linhas, se quiser.
CREATE TABLE IF NOT EXISTS core.audit_logs_default
    PARTITION OF core.audit_logs DEFAULT;

-- +goose Down
DROP TABLE IF EXISTS core.audit_logs_default;
