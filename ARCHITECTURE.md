# Architecture

## Built

```
gc-database (CLI)
  -> internal/control    catalog, operations, provisioning, migrations, verification, rollback
  -> internal/engine     guarded connections, preflight, password verifiers
  -> PostgreSQL 18.7+    gc_control catalog + one database per project
       -> pgBackRest     encrypted backups and WAL, through gc-recovery

gc-database serve (private Unix socket)
  -> GoreeCloud Identity access-token module    who is calling, checked online
  -> internal/api        one transaction per request, as the project's api role
  -> PostgreSQL          grants and row-level security decide

gc-database serve-admin (private Unix socket, switched off)
  -> internal/admin      named people, one application, plans, new sign-in
  -> internal/control    the same repeatable operations as the CLI
```

**One database per project.** Project `notes` gets database `gc_notes` and six roles:

| Role | Login | Can do |
| --- | --- | --- |
| `gc_notes_owner` | never | Owns every object |
| `gc_notes_migrate` | with an issued password | Changes the schema, only after `SET ROLE gc_notes_owner` |
| `gc_notes_app` | with an issued password | Reads and writes rows, calls functions in schema `app` |
| `gc_notes_reader` | with an issued password | Reads rows in schema `app` |
| `gc_notes_deploy` | only while `migrate` runs | Applies migrations as the owner |
| `gc_notes_api` | with an issued password | Nothing, until a migration grants a table to it |

**Names are reserved first.** The `gc_control` catalog records the project and all its engine names before the engine changes. A name that already exists is refused, never adopted.

**Every request has an operation ID.** `CREATE DATABASE` cannot run in a transaction, so provisioning is a series of steps that are safe to repeat. The same ID continues an interrupted operation. A finished ID returns its earlier result. One advisory lock per project keeps requests in order and is released if the process dies.

**A database is closed until it is safe.** It is created with connections disabled. PUBLIC access is removed before the first connection is possible.

**A migration runs as the project, never as the service.** A migration file is arbitrary SQL, and `RESET ROLE` returns to the session's own role. On a service session that role administers every project. So `migrate` opens a session for `gc_notes_deploy` with a random password that is never stored, and locks the role again when it ends.

**A migration and its history row commit together.** The row is in the project's own `gc_meta.migration` table. The script runs through PL/pgSQL `EXECUTE`, which refuses transaction commands, so a file cannot commit half of its work.

**The history is kept twice.** A project owner can edit its own table, so the control catalog holds a second copy. If they differ, `migrate` stops. The catalog records each migration before it runs, which tells a lost confirmation apart from tampering.

**The service role never reads a project's tables.** Selecting from a table or view can run code that the project wrote. Inside a project the service role reads system catalogs only. Pruning the record of changes uses the project's deploy login, like a migration.

**Verification only reports.** `verify` compares roles, memberships, grants, limits, settings and ownership with the plan. It never repairs silently.

**Rollback never deletes data.** It blocks new sessions, then counts objects, then drops the database only if it is empty.

**The API declares nothing by itself.** It serves a table only after a migration grants it to the api role and turns on row-level security. It reads grants and columns in each request's own transaction, so a change in the rules applies at once. Values are always parameters; names come only from the catalog.

**The API process cannot administer the engine.** It holds one limited login per project. It refuses to start with a login that has any extra right.

**A change names the version it is based on.** The version is a SHA-256 hash of the row as the API shows it. PostgreSQL compares it inside the write, and again after waiting for another writer, so there is no gap between the check and the change.

**The API signs in to Identity with a key.** No shared secret exists: Identity holds only the public half.

**Remote administration cannot reach stored data.** The two APIs are separate programs with separate Identity service names, so a token for one never works at the other. Actions that could read, change or destroy rows, or give out a password, exist only as commands on the server.

**A hidden thing and a missing thing look the same.** Both answer `not_found`.

**Recovery covers the engine, not one project.** A physical backup keeps the catalog and every project at the same moment, so operation IDs still work after a restore. `gc-recovery`, inside the engine image, is a small guard around pgBackRest: it refuses weak versions, open key files and used data directories. A restored engine does not archive until an operator turns it on, so a test restore cannot damage the repository.

## Decisions

- Text uses PostgreSQL's built-in `C.UTF-8` provider, so an operating system update cannot corrupt text indexes. Default order is by code point; use an ICU collation on a column that needs language-aware order.
- The service role is not a superuser. It has `CREATEDB` and `CREATEROLE`, and gives up its owner membership when provisioning ends.
- Direct dependencies are the `pgx` driver, GoreeCloud Identity's own access-token module, and the Go project's rate limiter.
- The data API is built here, not adopted from PostgREST. See [dependency decisions](IMPORTS.md).
- The language is Go until Codi can build network services and connect to PostgreSQL.

## Planned

Studio and SDK clients will use the data API through a qualified gateway, and a second API for [administration](docs/ADMIN-API.md), which is built and switched off. Each product keeps ownership of its data. SQLite clients will synchronize through Open Sync. Engine ports will stay private.
