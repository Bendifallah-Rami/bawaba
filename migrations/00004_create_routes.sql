-- +goose Up
-- A route is a name that clients can use as "model". The gateway tries its
-- models in order: position 1 first, then 2 if 1 fails, and so on.
CREATE TABLE routes (
    name     TEXT NOT NULL,
    position INTEGER NOT NULL CHECK (position > 0),
    model_id BIGINT NOT NULL REFERENCES models (id),
    PRIMARY KEY (name, position),
    UNIQUE (name, model_id) -- trying the same model twice is not a backup
);

-- +goose Down
DROP TABLE routes;
