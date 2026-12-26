-- Local test data: two fake models with invented prices, and a route that
-- tries "fake" first, then "fake-backup". Safe to run more than once.
INSERT INTO models (provider, name, context_size)
VALUES ('fake', 'fake', 8000), ('fake-backup', 'fake-backup', 8000)
ON CONFLICT (provider, name) DO NOTHING;

INSERT INTO model_prices (model_id, input_usd_per_million, output_usd_per_million, valid_from)
SELECT m.id, p.input, p.output, '2026-01-01 00:00:00+00'
FROM (VALUES ('fake', 0.30, 1.20), ('fake-backup', 0.60, 2.40)) AS p (name, input, output)
JOIN models m ON m.provider = p.name AND m.name = p.name
ON CONFLICT (model_id, valid_from) DO NOTHING;

INSERT INTO routes (name, position, model_id)
SELECT 'smart', r.position, m.id
FROM (VALUES (1, 'fake'), (2, 'fake-backup')) AS r (position, name)
JOIN models m ON m.provider = r.name AND m.name = r.name
ON CONFLICT DO NOTHING;
