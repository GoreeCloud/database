-- One-time engine preparation. Run as the engine superuser, for example:
--   psql -v ON_ERROR_STOP=1 -v provisioner_password="$(cat provisioner.password)" -f bootstrap.sql
-- The service role is not a superuser and cannot read project data.
\set ON_ERROR_STOP on
BEGIN;
-- Keep the password out of the server log, whatever the engine normally logs.
SET LOCAL log_statement = 'none';
SET LOCAL log_min_duration_statement = -1;
SET LOCAL log_min_error_statement = 'panic';
SET LOCAL password_encryption = 'scram-sha-256';
CREATE ROLE gc_provisioner LOGIN NOSUPERUSER CREATEDB CREATEROLE NOREPLICATION NOBYPASSRLS
    CONNECTION LIMIT 40 PASSWORD :'provisioner_password';
-- By default every login role may connect here, which would weaken isolation.
REVOKE ALL ON DATABASE postgres, template1 FROM PUBLIC;
GRANT CONNECT ON DATABASE postgres TO gc_provisioner;
COMMIT;
-- By default an error copies stored values into the log, and the log is not part
-- of the engine's storage. The program that caused the error still receives it.
ALTER SYSTEM SET log_min_messages = 'log';
ALTER SYSTEM SET log_min_error_statement = 'panic';
ALTER SYSTEM SET log_error_verbosity = 'terse';
SELECT pg_reload_conf() \g /dev/null
