-- ==============================================================================
-- 000006_r1_onboarding_hardening.down.sql
-- Ikonex Academy - Release 1 Onboarding concurrency hardening
-- Owner: Evans (@eojuma), Backend Engineer A
-- ==============================================================================

DROP INDEX IF EXISTS dormitories_school_lower_name_key;
DROP INDEX IF EXISTS terms_one_current_per_school;
DROP INDEX IF EXISTS academic_years_one_current_per_school;
