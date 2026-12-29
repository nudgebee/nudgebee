-- A bee's role (bee_<name>, created by CreateBeePrincipal) must be
-- identifiable without parsing the user-editable `description` field — a
-- normal role can carry any text there, and a real bee role's description can
-- be edited to drop a marker. is_bee_managed is set exactly once, by the bee
-- install code, and the generic custom-role write paths refuse to touch a
-- role that carries it (see guardNotBeeManagedRole).
ALTER TABLE "public"."custom_roles"
    ADD COLUMN IF NOT EXISTS "is_bee_managed" boolean NOT NULL DEFAULT false;

-- One-time backfill for roles created before this column existed. A role
-- qualifies only if it BOTH matches the bee-install naming convention AND is
-- actually held by a bee-kind user — either signal alone can false-positive
-- (an ordinary role named "bee_*", or a bee account later assigned some
-- unrelated role through the normal Account tab), but the combination can't
-- happen by accident. After this, is_bee_managed is the only thing anyone
-- checks — never re-derived from assignments again.
UPDATE "public"."custom_roles" cr
SET is_bee_managed = true
WHERE cr.is_system IS NOT TRUE
  AND cr.name LIKE 'bee\_%' ESCAPE '\'
  AND EXISTS (
    SELECT 1 FROM "public"."custom_role_assignments" cra
    JOIN "public"."users" u ON u.id = cra.principal_id
    WHERE cra.custom_role_id = cr.id
      AND cra.principal_type = 'user'
      AND u.kind = 'bee'
  );
