-- +goose Up
CREATE TABLE tenants (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE,
    status     TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
    id                    BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id             BIGINT NOT NULL REFERENCES tenants (id),
    -- SHA-256 of the key (32 bytes). The key itself is never stored.
    key_hash              BYTEA NOT NULL UNIQUE CHECK (octet_length(key_hash) = 32),
    rate_limit_per_minute INTEGER CHECK (rate_limit_per_minute > 0), -- NULL = no limit
    expires_at            TIMESTAMPTZ,                               -- NULL = never expires
    revoked_at            TIMESTAMPTZ,                               -- NULL = not revoked
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX api_keys_tenant_id_idx ON api_keys (tenant_id);

-- +goose Down
DROP TABLE api_keys;
DROP TABLE tenants;
