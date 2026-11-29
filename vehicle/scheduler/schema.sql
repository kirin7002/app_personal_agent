CREATE TABLE IF NOT EXISTS scheduled_plans (
    id VARCHAR(64) NOT NULL PRIMARY KEY,
    owner_key CHAR(64) NOT NULL,
    request_key CHAR(64) NOT NULL,
    scope_json TEXT NOT NULL,
    spec_json TEXT NOT NULL,
    status VARCHAR(24) NOT NULL,
    revision BIGINT NOT NULL,
    next_at BIGINT,
    UNIQUE (owner_key, request_key),
    UNIQUE (status, next_at, id)
);
CREATE TABLE IF NOT EXISTS scheduled_runs (
    id VARCHAR(64) NOT NULL PRIMARY KEY,
    plan_id VARCHAR(64) NOT NULL,
    plan_revision BIGINT NOT NULL,
    scheduled_at BIGINT NOT NULL,
    status VARCHAR(32) NOT NULL,
    lease_token VARCHAR(64),
    lease_until BIGINT,
    weather_handle VARCHAR(64) NOT NULL UNIQUE,
    temperature_c DOUBLE PRECISION,
    observed_at BIGINT,
    command_id VARCHAR(64),
    UNIQUE (plan_id, scheduled_at),
    UNIQUE (status, lease_until, id),
    FOREIGN KEY (plan_id) REFERENCES scheduled_plans(id)
);
