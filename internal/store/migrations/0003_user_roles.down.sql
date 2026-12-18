-- An empty hash matches no password, so directory users cannot sign in.
UPDATE users SET password_hash = '' WHERE password_hash IS NULL;

ALTER TABLE users
    ALTER COLUMN password_hash SET NOT NULL,
    DROP COLUMN ldap_dn,
    DROP COLUMN email,
    DROP COLUMN display_name,
    DROP COLUMN source,
    DROP COLUMN role;
