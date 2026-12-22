# Security

Development only. Use synthetic data and an engine on the same machine.

Report a vulnerability to the maintainer through a private channel, not a public issue. Do not test against live services.

## Enforced now, with tests

- The engine must be PostgreSQL 18.7 or a later 18 release, use SCRAM-SHA-256, and be reached by a Unix socket or loopback address.
- A superuser service role is refused. So is an engine where any database accepts connections from every role; PostgreSQL allows this for `postgres` and `template1` by default.
- The roles of one project cannot connect to another project, the control catalog, `postgres` or `template1`.
- Passwords are random, expire after at most 90 days, and go only to a new file with mode 0600. The engine receives a SCRAM verifier, not the password.
- Revoking a login also ends its open sessions.
- The catalog stores error codes, not engine messages.

## Known limits

- **There is no caller authorization.** Anyone who can read the engine file can use every command. GoreeCloud Identity must be qualified before a remote API or real data.
- `gc_provisioner` administers every project role. Someone who holds its password can regain access to every project, so protect it like a superuser password.
- PostgreSQL shows the names of all databases and roles to every login. Do not put private information in a project name.
- Timeouts are defaults that a session can change. Connection limits are enforced.
- `migrate` acts as the owner, so it can grant wider access inside its own project. `verify` reports grants to PUBLIC and objects with another owner, not every possible grant.
- There is no backup, encryption at rest, TLS transport, or audit log protected from the operator.
