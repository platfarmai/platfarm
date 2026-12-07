ALTER TABLE grants DROP CONSTRAINT IF EXISTS grants_service_id_role_user_id_key;
DROP INDEX IF EXISTS idx_grant_unique;
CREATE UNIQUE INDEX IF NOT EXISTS uq_grants_tenant_service_role_user ON grants (tenant_id, service_id, role, user_id);
