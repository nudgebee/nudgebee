-- #43871: a self-signup waits for an admin's approval between email
-- verification and tenant creation. The pending request lives on its
-- tenant_onboarding row; no tenant or user row exists until it is approved.
--
--   awaiting_approval  email verified, approval email sent to the approver
--   approved           approver accepted; onboarding is running (then 'done')
--   rejected           approver declined; a re-signup with the email is refused
--
-- approval_token is the approver's link, distinct from verification_token:
-- the signing-up user holds the verification token, so it must not approve.
--
-- tenant_onboarding holds a handful of rows, so the constraint swap and the
-- index build lock it for milliseconds.
ALTER TABLE "public"."tenant_onboarding" DROP CONSTRAINT IF EXISTS "verification_status_check";
ALTER TABLE "public"."tenant_onboarding" ADD CONSTRAINT "verification_status_check"
  CHECK (verification_status IN ('pending', 'done', 'expired', 'awaiting_approval', 'approved', 'rejected'));

ALTER TABLE "public"."tenant_onboarding" ADD COLUMN IF NOT EXISTS "approval_token" text;
CREATE UNIQUE INDEX IF NOT EXISTS "tenant_onboarding_approval_token_key" ON "public"."tenant_onboarding" ("approval_token");
