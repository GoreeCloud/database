-- Run once as the engine superuser, after deploy/bootstrap.sql:
--   psql -v ON_ERROR_STOP=1 -v backup_password="$(cat backup.password)" -f backup-role.sql
-- The role controls backups but cannot connect to a project database.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL log_statement = 'none';
SET LOCAL log_min_duration_statement = -1;
SET LOCAL log_min_error_statement = 'panic';
SET LOCAL password_encryption = 'scram-sha-256';
CREATE ROLE gc_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS
    CONNECTION LIMIT 4 PASSWORD :'backup_password';
GRANT CONNECT ON DATABASE postgres TO gc_backup;
GRANT pg_read_all_settings, pg_checkpoint TO gc_backup;
GRANT EXECUTE ON FUNCTION pg_backup_start(text, boolean), pg_backup_stop(boolean),
    pg_switch_wal(), pg_create_restore_point(text) TO gc_backup;
COMMIT;
