-- ==============================================================================
-- 000006_r1_onboarding_hardening.up.sql
-- Ikonex Academy - Release 1 Onboarding concurrency hardening
-- Owner: Evans (@eojuma), Backend Engineer A
-- ==============================================================================

-- ------------------------------------------------------------------------------
-- At most one current academic year per school (PR #10 review finding 4).
-- The setup wizard already clears other years in the same transaction; this
-- partial unique index backstops concurrent setup requests for different years.
-- ------------------------------------------------------------------------------
UPDATE academic_years a
   SET is_current = FALSE
  FROM academic_years b
 WHERE a.school_id = b.school_id
   AND a.is_current
   AND b.is_current
   AND (a.created_at, a.id) < (b.created_at, b.id);

CREATE UNIQUE INDEX IF NOT EXISTS academic_years_one_current_per_school
    ON academic_years (school_id) WHERE is_current;

-- ------------------------------------------------------------------------------
-- At most one current term per school. Prior-year terms were never cleared,
-- leaving term 1 current in several academic years (PR #10 review finding 4).
-- ------------------------------------------------------------------------------
WITH ranked AS (
    SELECT id,
           ROW_NUMBER() OVER (PARTITION BY school_id ORDER BY id DESC) AS rn
      FROM terms
     WHERE is_current
)
UPDATE terms t
   SET is_current = FALSE
  FROM ranked r
 WHERE t.id = r.id AND r.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS terms_one_current_per_school
    ON terms (school_id) WHERE is_current;

-- ------------------------------------------------------------------------------
-- Case-insensitive dormitory names per school. The wizard deduped with a
-- SELECT-then-INSERT, which races under concurrent retries/double-submits with
-- no supporting constraint (PR #10 review finding 3).
-- Dedupe first so the unique index can be created on existing data: keep the
-- lowest-id dormitory per school+lower(name), repoint students to it, then
-- remove the duplicates.
-- ------------------------------------------------------------------------------
WITH ranked AS (
    SELECT id,
           school_id,
           FIRST_VALUE(id) OVER (PARTITION BY school_id, lower(name) ORDER BY id) AS keep_id,
           ROW_NUMBER() OVER (PARTITION BY school_id, lower(name) ORDER BY id) AS rn
      FROM dormitories
)
UPDATE students s
   SET current_dormitory_id = r.keep_id
  FROM ranked r
 WHERE s.current_dormitory_id = r.id AND r.rn > 1;

WITH ranked AS (
    SELECT id,
           ROW_NUMBER() OVER (PARTITION BY school_id, lower(name) ORDER BY id) AS rn
      FROM dormitories
)
DELETE FROM dormitories d
 USING ranked r
 WHERE d.id = r.id AND r.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS dormitories_school_lower_name_key
    ON dormitories (school_id, lower(name));
