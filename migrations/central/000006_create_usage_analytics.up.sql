CREATE TABLE IF NOT EXISTS usage_daily_stats (
    school_id UUID NOT NULL REFERENCES schools(id) ON DELETE CASCADE,
    activity_date DATE NOT NULL,
    user_id INTEGER NOT NULL,
    user_role VARCHAR(32) NOT NULL,
    class_id INTEGER NOT NULL DEFAULT 0,
    student_id INTEGER NOT NULL DEFAULT 0,
    feature_code VARCHAR(40) NOT NULL,
    request_count INTEGER NOT NULL DEFAULT 0,
    visit_count INTEGER NOT NULL DEFAULT 0,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (school_id, activity_date, user_id, class_id, student_id, feature_code)
);

CREATE INDEX IF NOT EXISTS idx_usage_daily_date_school ON usage_daily_stats (activity_date, school_id);
CREATE INDEX IF NOT EXISTS idx_usage_daily_school_class_date ON usage_daily_stats (school_id, class_id, activity_date);
CREATE INDEX IF NOT EXISTS idx_usage_daily_school_student_date ON usage_daily_stats (school_id, student_id, activity_date);
CREATE INDEX IF NOT EXISTS idx_usage_daily_school_feature_date ON usage_daily_stats (school_id, feature_code, activity_date);
CREATE INDEX IF NOT EXISTS idx_usage_daily_school_role_date ON usage_daily_stats (school_id, user_role, activity_date);

CREATE TABLE IF NOT EXISTS usage_user_daily (
    school_id UUID NOT NULL REFERENCES schools(id) ON DELETE CASCADE,
    activity_date DATE NOT NULL,
    user_id INTEGER NOT NULL,
    user_role VARCHAR(32) NOT NULL,
    session_count INTEGER NOT NULL DEFAULT 0,
    request_count INTEGER NOT NULL DEFAULT 0,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (school_id, activity_date, user_id)
);

CREATE INDEX IF NOT EXISTS idx_usage_user_daily_date_school ON usage_user_daily (activity_date, school_id);
CREATE INDEX IF NOT EXISTS idx_usage_user_daily_school_role_date ON usage_user_daily (school_id, user_role, activity_date);
