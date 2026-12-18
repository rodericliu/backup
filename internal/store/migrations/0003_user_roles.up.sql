-- Roles (PRD U-4): administrators manage, users only read. source is local
-- or ldap; directory users have no password hash. Existing users were all
-- administrators and stay so.
ALTER TABLE users
    ADD COLUMN role         text NOT NULL DEFAULT 'user' CHECK (role IN ('admin', 'user')),
    ADD COLUMN source       text NOT NULL DEFAULT 'local' CHECK (source IN ('local', 'ldap')),
    ADD COLUMN display_name text NOT NULL DEFAULT '',
    ADD COLUMN email        text NOT NULL DEFAULT '',
    ADD COLUMN ldap_dn      text NOT NULL DEFAULT '',
    ALTER COLUMN password_hash DROP NOT NULL;

UPDATE users SET role = 'admin';
