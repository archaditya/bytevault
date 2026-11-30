ALTER TABLE ephemeral_shares ADD COLUMN IF NOT EXISTS description TEXT;

---- create above / drop below ----

ALTER TABLE ephemeral_shares DROP COLUMN IF EXISTS description;
