-- Rollback Migration 000045

DROP TABLE IF EXISTS club_lesson_topics;
ALTER TABLE clubs DROP COLUMN IF EXISTS room;

DROP TABLE IF EXISTS announcement_views;
ALTER TABLE announcements DROP COLUMN IF EXISTS views_count;
ALTER TABLE announcements DROP COLUMN IF EXISTS send_telegram;
ALTER TABLE announcements DROP COLUMN IF EXISTS send_web;
ALTER TABLE announcements DROP COLUMN IF EXISTS is_draft;

ALTER TABLE menu_comments DROP COLUMN IF EXISTS read_at;
ALTER TABLE menu_comments DROP COLUMN IF EXISTS is_read;
ALTER TABLE grade_comments DROP COLUMN IF EXISTS read_at;
ALTER TABLE grade_comments DROP COLUMN IF EXISTS is_read;

DROP TABLE IF EXISTS school_bell_times;
ALTER TABLE class_schedule_exceptions DROP COLUMN IF EXISTS teacher_id;
ALTER TABLE class_schedule_exceptions DROP COLUMN IF EXISTS reason;
ALTER TABLE class_schedules DROP COLUMN IF EXISTS room;

DROP INDEX IF EXISTS idx_parent_access_codes_parent_id;
ALTER TABLE parent_access_codes DROP COLUMN IF EXISTS parent_id;
