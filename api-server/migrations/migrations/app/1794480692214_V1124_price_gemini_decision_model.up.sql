-- Price for Google's Gemini decision model. Decision calls are recorded in
-- llm_conversation_token_usage under provider 'googleai' with the configured model
-- 'gemini-decision-1'; without a row they count as unpriced. $0.10 per million
-- input tokens (paid tier), output free: the model generates no tokens (Google's
-- published rate on 2026-11-12). Its input accepts text, image, audio, video
-- and PDF, so supports_image_input is true.
-- Lock window: only llm_model_pricing is touched (one row).
INSERT INTO llm_model_pricing (model_name, provider_name, tenant_id,
    cost_per_million_input_tokens, cost_per_million_output_tokens, supports_image_input)
SELECT 'gemini-decision-1', 'googleai', NULL, 0.10, 0, true
WHERE NOT EXISTS (
    SELECT 1 FROM llm_model_pricing p
    WHERE p.tenant_id IS NULL AND p.provider_name = 'googleai' AND p.model_name = 'gemini-decision-1'
);
