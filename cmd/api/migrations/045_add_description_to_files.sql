ALTER TABLE files ADD COLUMN IF NOT EXISTS description TEXT;

---- create above / drop below ----

ALTER TABLE files DROP COLUMN IF EXISTS description;
