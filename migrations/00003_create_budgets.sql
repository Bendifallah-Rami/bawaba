-- +goose Up
-- The most a tenant can spend per calendar month (UTC), shared by all its keys.
-- A tenant without a row has no budget limit.
CREATE TABLE budgets (
    tenant_id         BIGINT PRIMARY KEY REFERENCES tenants (id), -- one budget per tenant
    monthly_limit_usd NUMERIC(14, 6) NOT NULL CHECK (monthly_limit_usd > 0),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE budgets;
