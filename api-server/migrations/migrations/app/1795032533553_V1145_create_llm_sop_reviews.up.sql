-- Stored SOP reviews (#44657): the automation plan a knowledge-base document was
-- reviewed into, kept after the review instead of expiring from the cache an hour
-- later. Insert-only: reviewing again adds a row and keeps the earlier ones, and a
-- document's current plan is its newest row.
--
-- document_ref is the document's stable identity. document_id is the vector-index
-- point id, which is derived from the content and changes on re-sync, so it is only
-- kept as an attribute. document_ref is the document's Fact/SOP key when it has one,
-- "kb:<kb_id>" for a knowledge base that is itself one document, and the document id
-- otherwise.
--
-- content_hash is the sha256 of the exact text the model reviewed; its first six hex
-- characters are the version a plan is shown with. truncated says that text was only
-- part of the document.
--
-- No coverage columns yet: nothing reads them, and the SOP list that will (#44658)
-- adds them with a backfill from review->'coverage'.
--
-- account_id is the account the review was run for, not the knowledge base's owner:
-- an organisation knowledge base is reviewed per account. kb_id is the knowledge-base
-- row the review was made through; deleting that row deletes those reviews.
--
-- New table only: no rewrite, no lock on existing data.
CREATE TABLE IF NOT EXISTS public.llm_sop_reviews (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id UUID NOT NULL,
    kb_id UUID NOT NULL,
    document_ref TEXT NOT NULL,
    document_id TEXT NOT NULL,
    document_key TEXT NOT NULL DEFAULT '',
    content_hash TEXT NOT NULL,
    truncated BOOLEAN NOT NULL DEFAULT FALSE,
    -- The whole plan, coverage counts included (review->'coverage').
    review JSONB NOT NULL,
    reviewed_by UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT llm_sop_reviews_account_id_fkey FOREIGN KEY (account_id)
        REFERENCES public.cloud_accounts(id) ON DELETE CASCADE,
    CONSTRAINT llm_sop_reviews_kb_id_fkey FOREIGN KEY (kb_id)
        REFERENCES public.llm_knowledgebases(id) ON DELETE CASCADE,
    CONSTRAINT llm_sop_reviews_reviewed_by_fkey FOREIGN KEY (reviewed_by)
        REFERENCES public.users(id) ON DELETE SET NULL
);

-- A document's latest review, and every document's latest for an account. Not per
-- knowledge base: document_ref already names the collection (or the knowledge base,
-- for "kb:<kb_id>"), and knowledge-base rows that share a collection share its reviews.
CREATE INDEX IF NOT EXISTS idx_llm_sop_reviews_latest
    ON public.llm_sop_reviews (account_id, document_ref, created_at DESC);

-- Keeps a knowledge-base delete from scanning the table for its reviews.
CREATE INDEX IF NOT EXISTS idx_llm_sop_reviews_kb_id ON public.llm_sop_reviews (kb_id);

COMMENT ON TABLE public.llm_sop_reviews IS 'SOP automation-plan reviews of knowledge-base documents, one row per review';
