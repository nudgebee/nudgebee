-- Takes ai_kbs Read back from bee account roles. Only for a rollback together
-- with the code: a runbook-server still on baselineGrants with ai_kbs grants it
-- again on the bee's next upgrade.
DELETE FROM "public"."custom_role_permissions" p
USING "public"."custom_roles" cr
WHERE p.custom_role_id = cr.id
  AND cr.is_bee_managed
  AND p.module = 'ai_kbs'
  AND p.class = 'Read';
