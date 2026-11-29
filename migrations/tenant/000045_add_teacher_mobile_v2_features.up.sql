-- Migration 000045: Teacher Mobile v2 & Backend Gaps Enhancements

-- 1. Parent 6-digit access codes linking directly to parent user (and nullable student/phone)
ALTER TABLE parent_access_codes ADD COLUMN IF NOT EXISTS parent_id INT REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE parent_access_codes ALTER COLUMN student_id DROP NOT NULL;
ALTER TABLE parent_access_codes ALTER COLUMN parent_phone DROP NOT NULL;
CREATE INDEX IF NOT EXISTS idx_parent_access_codes_parent_id ON parent_access_codes(parent_id);

-- 2. Schedule rooms, bell times, and exception metadata (reason + teacher override)
ALTER TABLE class_schedules ADD COLUMN IF NOT EXISTS room VARCHAR(100) NOT NULL DEFAULT '';
ALTER TABLE class_schedule_exceptions ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT '';
ALTER TABLE class_schedule_exceptions ADD COLUMN IF NOT EXISTS teacher_id INT REFERENCES users(id) ON DELETE SET NULL;

CREATE TABLE IF NOT EXISTS school_bell_times (
    id SERIAL PRIMARY KEY,
    lesson_number INT NOT NULL UNIQUE CHECK (lesson_number BETWEEN 1 AND 10),
    start_time VARCHAR(10) NOT NULL,
    end_time VARCHAR(10) NOT NULL,
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

-- 3. Comment read tracking
ALTER TABLE grade_comments ADD COLUMN IF NOT EXISTS is_read BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE grade_comments ADD COLUMN IF NOT EXISTS read_at TIMESTAMP;
ALTER TABLE menu_comments ADD COLUMN IF NOT EXISTS is_read BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE menu_comments ADD COLUMN IF NOT EXISTS read_at TIMESTAMP;

-- 4. Announcements drafts, delivery channels, and unique view tracking
ALTER TABLE announcements ADD COLUMN IF NOT EXISTS is_draft BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE announcements ADD COLUMN IF NOT EXISTS send_web BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE announcements ADD COLUMN IF NOT EXISTS send_telegram BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE announcements ADD COLUMN IF NOT EXISTS views_count INT NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS announcement_views (
    announcement_id INT NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
    user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    viewed_at TIMESTAMP NOT NULL DEFAULT NOW(),
    PRIMARY KEY (announcement_id, user_id)
);

-- 5. Clubs room & per-date lesson topic
ALTER TABLE clubs ADD COLUMN IF NOT EXISTS room VARCHAR(100) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS club_lesson_topics (
    club_id INT NOT NULL REFERENCES clubs(id) ON DELETE CASCADE,
    lesson_date DATE NOT NULL,
    topic TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
    PRIMARY KEY (club_id, lesson_date)
);
