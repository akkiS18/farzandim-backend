CREATE TABLE IF NOT EXISTS usage_user_endpoint_daily (
    school_id UUID NOT NULL REFERENCES schools(id) ON DELETE CASCADE,
    activity_date DATE NOT NULL,
    user_id INTEGER NOT NULL,
    user_role VARCHAR(32) NOT NULL,
    feature_code VARCHAR(40) NOT NULL,
    http_method VARCHAR(10) NOT NULL,
    route_path VARCHAR(180) NOT NULL,
    request_count INTEGER NOT NULL DEFAULT 0,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (school_id, activity_date, user_id, http_method, route_path)
);

CREATE INDEX IF NOT EXISTS idx_usage_endpoint_daily_lookup
    ON usage_user_endpoint_daily (school_id, activity_date, user_id);
