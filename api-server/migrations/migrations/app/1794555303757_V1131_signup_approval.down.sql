-- Rows in the new states have no meaning to the old code: an unapproved
-- request becomes an expired one (the user signs up again), a decided one done.
UPDATE "public"."tenant_onboarding" SET verification_status = 'expired' WHERE verification_status = 'awaiting_approval';
UPDATE "public"."tenant_onboarding" SET verification_status = 'done' WHERE verification_status IN ('approved', 'rejected');

DROP INDEX IF EXISTS "public"."tenant_onboarding_approval_token_key";
ALTER TABLE "public"."tenant_onboarding" DROP COLUMN IF EXISTS "approval_token";

ALTER TABLE "public"."tenant_onboarding" DROP CONSTRAINT IF EXISTS "verification_status_check";
ALTER TABLE "public"."tenant_onboarding" ADD CONSTRAINT "verification_status_check"
  CHECK (verification_status IN ('pending', 'done', 'expired'));
