ALTER TABLE resume ADD COLUMN seed_ratio_limit REAL;
ALTER TABLE resume ADD COLUMN seed_time_limit_sec INTEGER;
ALTER TABLE resume ADD COLUMN seed_idle_limit_sec INTEGER;
ALTER TABLE resume ADD COLUMN seed_limit_action TEXT;
