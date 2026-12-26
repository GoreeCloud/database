# Security

Development only. Use synthetic data and an engine on the same machine.

Report a vulnerability to the maintainer through a private channel, not a public issue. Do not test against live services.

## Enforced now, with tests

- The engine must be PostgreSQL 18.7 or a later 18 release, use SCRAM-SHA-256, and be reached by a Unix socket or loopback address.
- A superuser service role is refused. So is an engine where any database accepts connections from every role; PostgreSQL allows this for `postgres` and `template1` by default.
- The roles of one project cannot connect to another project, the control catalog, `postgres` or `template1`.
- Passwords are random, expire after at most 90 days, and go only to a new file with mode 0600. The engine receives a SCRAM verifier, not the password.
- Revoking a login also ends its open sessions.
- Migrations run on a project login that is locked at all other times. Tests try to reach the service role, another project, server files and server programs from a migration.
- A project that rewrites its own migration history is detected before the next migration, and nothing it wrote runs as the service role.
- The catalog stores error codes, not engine messages.
- The engine's log holds no stored values: errors go only to the program that caused them. `preflight` refuses an engine that logs them.
- Backups and archived WAL are encrypted with AES-256. pgBackRest versions before 2.59.3 are refused, because they could create weak keys.
- The backup role is not a superuser and cannot connect to a project database.
- The data API checks every token with GoreeCloud Identity while handling the request. If Identity cannot answer, the request is refused.
- Tests try to reach another person's rows, another project and undeclared tables through the API, and mix callers on shared connections.
- API errors carry a code only. The log never holds a token, a filter, a value or a person's ID.
- Every change through the API is recorded with its caller, in the same transaction. Entries are removed after one year.
- The API limits the requests of each application and each person.
- The API signs in to Identity with a private key, not a shared secret.
- The data API's container has no port, no internet access, no capabilities and a read-only file system. It holds one login for each project that it serves, and no administration password.
- The administration API is switched off by default. It accepts only named people, through one application, with a new sign-in for each change. It has no action that reaches rows or passwords.
- Copies go only to an enrolled drive. A changed or mostly missing source never overwrites a good copy.

## Known limits

- A flaw that runs an attacker's code inside the administration API would reach every project, because that process holds the `gc_provisioner` password. It needs its own operating system account before real data.
- **The administration commands have no caller authorization.** Anyone who can read the engine file can use every command.
- **Neither API is connected to a running Identity service yet.** The tests use a stand-in for the many refusals, and disposable copies of the real engine and of Identity's own build for sign-in, passkeys, revocation, sign-out and disabled accounts.
- The API trusts the policies that a project writes. A policy of `USING (true)` shows every row to every allowed application.
- The API's login can read any row if someone uses it outside the API and sets the caller name. Protect its credential file.
- `gc_provisioner` administers every project role. Someone who holds its password can regain access to every project, so protect it like a superuser password.
- PostgreSQL shows the names of all databases and roles to every login. Do not put private information in a project name.
- A login can change its own password, but not its expiry date.
- If a migration grants access to PUBLIC, `migrate` reports it only after the change is committed.
- If the tool is killed during `migrate`, the deploy login stays open for up to one hour, with a password nobody has. `verify` reports it, and the next `migrate` closes it.
- Timeouts are defaults that a session can change. Connection limits are enforced.
- The `migrate` and `deploy` roles act as the owner, so a migration can read, change or delete everything in its own project, and can grant wider access inside its own project. `verify` reports grants to PUBLIC and objects with another owner, not every possible grant.
- Backups are encrypted; the engine's own data directory is not. [The options are tested](docs/STORAGE.md), and none is in use yet.
- With `log_statement=ddl`, the log keeps the whole text of a DDL command, with every value in it. The development engine does not use it.
- Anyone with the backup key and the repository can read every project. Losing the key makes every backup useless.
- AES-CBC hides backup contents but does not prove who wrote them. Someone who can write to the repository could replace files. The copy detects a changed file only if the size differs, or in the weekly test restore.
- There is no TLS transport, and no audit log protected from the operator or the project's owner role.
