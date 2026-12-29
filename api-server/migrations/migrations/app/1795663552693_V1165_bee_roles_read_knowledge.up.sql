-- Bees read their accounts' knowledge (the agent's KBs, SOPs and skills) as
-- ai_kbs Read, like anyone whose access comes from custom roles (#44593). New
-- installs get the grant from runbook-server's baselineGrants; this gives it
-- once to the bees installed before that. From here on the installer is the
-- source of truth: an upgrade replaces the role's grants with installGrants,
-- which include it.
--
-- Only a bee's account role (bee_<name>, assigned per account) reads data.
-- Its integration role (bee_<name>.integrations) is assigned per integration
-- entry and holds integrations.<type> grants only, so it is left alone.
INSERT INTO "public"."custom_role_permissions" ("custom_role_id", "module", "class")
SELECT cr.id, 'ai_kbs', 'Read'
FROM "public"."custom_roles" cr
WHERE cr.is_bee_managed
  AND EXISTS (
    SELECT 1 FROM "public"."custom_role_assignments" cra
    WHERE cra.custom_role_id = cr.id
      AND cra.entity_type = 'account'
  )
  AND NOT EXISTS (
    SELECT 1 FROM "public"."custom_role_permissions" p
    WHERE p.custom_role_id = cr.id
      AND p.module = 'ai_kbs'
      AND p.class = 'Read'
  );
