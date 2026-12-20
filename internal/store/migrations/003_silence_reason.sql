-- A silence says why: the person who adds it writes a short reason.
ALTER TABLE silences ADD COLUMN reason text NOT NULL DEFAULT '';
