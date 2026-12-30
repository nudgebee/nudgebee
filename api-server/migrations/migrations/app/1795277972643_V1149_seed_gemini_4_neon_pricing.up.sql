-- gemini-4-neon was missing from the V1135 catalog refresh, which seeded the other three
-- Gemini 4 models. Without a row its calls record no cost and fall to the output floor.
-- Rates from https://aistudio.google.com/docs/pricing#gemini-4-neon (Standard tier,
-- 2026-11-21). Gemini 4 has no explicit caching, so cache creation is 0.
-- Lock window: one row inserted into llm_model_pricing.
INSERT INTO llm_model_pricing (model_name, provider_name, tenant_id,
    cost_per_million_input_tokens, cost_per_million_output_tokens, cost_per_million_cached_input_tokens, cost_per_million_cache_creation_tokens, max_context_tokens, max_output_tokens, supports_image_input)
SELECT 'gemini-4-neon', 'googleai', NULL, 3.0, 15.0, 0.15, 0, 1048576, 65536, true
WHERE NOT EXISTS (SELECT 1 FROM llm_model_pricing p WHERE p.tenant_id IS NULL AND p.provider_name = 'googleai' AND p.model_name = 'gemini-4-neon');
