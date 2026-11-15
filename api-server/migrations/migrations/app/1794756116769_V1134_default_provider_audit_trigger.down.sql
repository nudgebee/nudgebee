-- Rollback: stop auditing default log / metrics / traces provider changes.
-- Audit rows already written are kept.

DROP TRIGGER IF EXISTS audit_ica_default_provider_ins_pg ON integrations_cloud_accounts;
DROP TRIGGER IF EXISTS audit_ica_default_provider_upd_pg ON integrations_cloud_accounts;
DROP TRIGGER IF EXISTS audit_ica_default_provider_del_pg ON integrations_cloud_accounts;
DROP TRIGGER IF EXISTS audit_integrations_default_provider_del_pg ON integrations;

DROP FUNCTION IF EXISTS fn_audit_default_provider_integration_delete();
DROP FUNCTION IF EXISTS fn_audit_default_provider_ica();
DROP FUNCTION IF EXISTS fn_audit_default_provider_write(uuid, uuid, uuid, text, boolean, boolean, text, text, text);
