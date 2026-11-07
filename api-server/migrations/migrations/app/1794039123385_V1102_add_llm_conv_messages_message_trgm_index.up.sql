-- Trigram index for the Ask-Nudgebee conversation search (#43351):
--   ... lc.id::uuid IN (SELECT ms.conversation_id FROM llm_conversation_messages ms
--                      WHERE ms.conversation_id IS NOT NULL
--                        AND (left(ms.message, 1000) ILIKE '%<text>%'))
--
-- The search box matches title OR any message. Without an index that means
-- reading every message's text: on dev, 349k messages hold 9.9 GB of it, mostly
-- machine-written investigation prompts, and one ILIKE pass took 140-165s. The
-- old query avoided that only by AND-ing the message match with the title
-- match, which returned the wrong conversations.
--
-- The index covers left(message, 1000), not the whole message: what people
-- type averages ~600 characters, while indexing the full 10 GB of prompts and
-- payloads would make a huge index of text nobody searches. The expression must
-- stay byte-identical to conversationMessageSearchExpr in
-- api-server/services/query/metadata.go, or the planner will not use it.
--
-- NOT CONCURRENTLY: the migrations-lint gate rejects CONCURRENTLY outright, and
-- the fresh-DB smoke test runs each migration in a transaction. Per that gate's
-- instructions the index is pre-applied CONCURRENTLY by hand against each live
-- database *before* this merges, which makes the statement below a no-op there.
-- Where it does run (on-prem upgrades), it holds a SHARE lock on
-- llm_conversation_messages for the build — new chat messages wait until it
-- finishes. Build time not yet measured: record the dev CONCURRENTLY build
-- time here when pre-applying. On dev, one pass over all message prefixes
-- takes ~12s, so expect the build to be in the tens of seconds to minutes.
--
-- NOT YET APPLIED ANYWHERE.
-- STILL REQUIRED BEFORE MERGE: dev, test, prod — run
--   CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_llm_conv_messages_message_trgm
--       ON llm_conversation_messages USING gin (left(message, 1000) gin_trgm_ops);

CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE INDEX IF NOT EXISTS idx_llm_conv_messages_message_trgm
    ON llm_conversation_messages USING gin (left(message, 1000) gin_trgm_ops);
