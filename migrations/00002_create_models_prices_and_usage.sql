-- +goose Up
CREATE TABLE models (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    provider     TEXT NOT NULL,
    name         TEXT NOT NULL,
    context_size INTEGER NOT NULL CHECK (context_size > 0), -- in tokens
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (provider, name)
);

-- A price change is a new row, so old prices are never lost.
CREATE TABLE model_prices (
    id                     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    model_id               BIGINT NOT NULL REFERENCES models (id),
    input_usd_per_million  NUMERIC(12, 6) NOT NULL CHECK (input_usd_per_million >= 0),
    output_usd_per_million NUMERIC(12, 6) NOT NULL CHECK (output_usd_per_million >= 0),
    valid_from             TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (model_id, valid_from)
);

CREATE TABLE usage_events (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Unique, so saving the same request twice cannot bill it twice.
    request_id    UUID NOT NULL UNIQUE,
    api_key_id    BIGINT NOT NULL REFERENCES api_keys (id),
    model_id      BIGINT NOT NULL REFERENCES models (id),
    input_tokens  INTEGER NOT NULL CHECK (input_tokens >= 0),
    output_tokens INTEGER NOT NULL CHECK (output_tokens >= 0),
    -- Cost at the time of the request. Later price changes do not affect it.
    cost_usd      NUMERIC(20, 12) NOT NULL CHECK (cost_usd >= 0),
    latency_ms    INTEGER NOT NULL CHECK (latency_ms >= 0),
    status        TEXT NOT NULL CHECK (status IN ('completed', 'cancelled', 'failed')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- For "how much did this key use since this date?"
CREATE INDEX usage_events_api_key_id_created_at_idx ON usage_events (api_key_id, created_at);

-- +goose Down
DROP TABLE usage_events;
DROP TABLE model_prices;
DROP TABLE models;
