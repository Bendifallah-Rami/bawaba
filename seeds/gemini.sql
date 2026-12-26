-- Gemini 3.1 Flash-Lite, with Google's paid price in December 2026.
-- Safe to run more than once. The gateway also needs GEMINI_API_KEY in .env.
INSERT INTO models (provider, name, context_size)
VALUES ('gemini', 'gemini-3.1-flash-lite', 1048576)
ON CONFLICT (provider, name) DO NOTHING;

INSERT INTO model_prices (model_id, input_usd_per_million, output_usd_per_million, valid_from)
SELECT id, 0.25, 1.50, '2026-12-01 00:00:00+00'
FROM models
WHERE provider = 'gemini' AND name = 'gemini-3.1-flash-lite'
ON CONFLICT (model_id, valid_from) DO NOTHING;
