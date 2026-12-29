CREATE TABLE IF NOT EXISTS global_users (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    google_sub VARCHAR(255) UNIQUE,
    email VARCHAR(255) UNIQUE,
    first_name VARCHAR(120) NOT NULL DEFAULT '',
    last_name VARCHAR(120) NOT NULL DEFAULT '',
    avatar_url TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS global_children (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    first_name VARCHAR(120) NOT NULL,
    last_name VARCHAR(120) NOT NULL DEFAULT '',
    grade_level INT NOT NULL DEFAULT 1,
    source VARCHAR(32) NOT NULL DEFAULT 'PUBLIC_GAMES',
    public_games_student_id BIGSERIAL UNIQUE,
    school_id UUID REFERENCES schools(id) ON DELETE SET NULL,
    school_student_id INT,
    school_class_name VARCHAR(128) NOT NULL DEFAULT '',
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_global_children_school_student
    ON global_children (school_id, school_student_id)
    WHERE school_id IS NOT NULL AND school_student_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS global_user_children (
    global_user_id UUID NOT NULL REFERENCES global_users(id) ON DELETE CASCADE,
    global_child_id UUID NOT NULL REFERENCES global_children(id) ON DELETE CASCADE,
    role VARCHAR(32) NOT NULL DEFAULT 'OWNER',
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    PRIMARY KEY (global_user_id, global_child_id)
);

CREATE TABLE IF NOT EXISTS global_user_school_links (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    global_user_id UUID NOT NULL REFERENCES global_users(id) ON DELETE CASCADE,
    school_id UUID NOT NULL REFERENCES schools(id) ON DELETE CASCADE,
    tenant_parent_id INT NOT NULL,
    linked_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    UNIQUE (global_user_id, school_id)
);

CREATE TABLE IF NOT EXISTS student_keys (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    key_code VARCHAR(32) NOT NULL UNIQUE,
    target_type VARCHAR(32) NOT NULL,
    school_id UUID REFERENCES schools(id) ON DELETE CASCADE,
    school_student_id INT,
    global_child_id UUID REFERENCES global_children(id) ON DELETE CASCADE,
    created_by VARCHAR(128) NOT NULL DEFAULT '',
    expires_at TIMESTAMP WITH TIME ZONE,
    revoked_at TIMESTAMP WITH TIME ZONE,
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_student_keys_school_student
    ON student_keys (school_id, school_student_id)
    WHERE school_id IS NOT NULL AND school_student_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_student_keys_global_child
    ON student_keys (global_child_id)
    WHERE global_child_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS child_merge_history (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    from_global_child_id UUID NOT NULL,
    from_public_student_id BIGINT NOT NULL,
    to_school_id UUID NOT NULL,
    to_school_student_id INT NOT NULL,
    merged_by_user_id UUID NOT NULL REFERENCES global_users(id) ON DELETE CASCADE,
    snapshot_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    merged_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    UNIQUE (from_global_child_id, to_school_id, to_school_student_id)
);
