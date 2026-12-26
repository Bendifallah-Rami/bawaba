-- Local test data: the fake model and an invented price.
-- Safe to run more than once.
INSERT INTO models (provider, name, context_size)
VALUES ('fake', 'fake', 8000)
ON CONFLICT (provider, name) DO NOTHING;

INSERT INTO model_prices (model_id, input_usd_per_million, output_usd_per_million, valid_from)
SELECT id, 0.30, 1.20, '2026-01-01 00:00:00+00'
FROM models
WHERE provider = 'fake' AND name = 'fake'
ON CONFLICT (model_id, valid_from) DO NOTHING;
