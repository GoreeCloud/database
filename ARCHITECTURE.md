# Architecture

## Built

```
gc-database (CLI)
  -> internal/control    catalog, operations, provisioning, verification, rollback
  -> internal/engine     guarded connections, preflight, password verifiers
  -> PostgreSQL 18.7+    gc_control catalog + one database per project
```

**One database per project.** Project `notes` gets database `gc_notes` and four roles:

| Role | Login | Can do |
| --- | --- | --- |
| `gc_notes_owner` | never | Owns every object |
| `gc_notes_migrate` | with an issued password | Changes the schema, only after `SET ROLE gc_notes_owner` |
| `gc_notes_app` | with an issued password | Reads and writes rows, calls functions in schema `app` |
| `gc_notes_reader` | with an issued password | Reads rows in schema `app` |

**Names are reserved first.** The `gc_control` catalog records the project and all its engine names before the engine changes. A name that already exists is refused, never adopted.

**Every request has an operation ID.** `CREATE DATABASE` cannot run in a transaction, so provisioning is a series of steps that are safe to repeat. The same ID continues an interrupted operation. A finished ID returns its earlier result. One advisory lock per project keeps requests in order and is released if the process dies.

**A database is closed until it is safe.** It is created with connections disabled. PUBLIC access is removed before the first connection is possible.

**Verification only reports.** `verify` compares roles, memberships, grants, limits, settings and ownership with the plan. It never repairs silently.

**Rollback never deletes data.** It blocks new sessions, then counts objects, then drops the database only if it is empty.

## Decisions

- Text uses PostgreSQL's built-in `C.UTF-8` provider, so an operating system update cannot corrupt text indexes. Default order is by code point; use an ICU collation on a column that needs language-aware order.
- The service role is not a superuser. It has `CREATEDB` and `CREATEROLE`, and gives up its owner membership when provisioning ends.
- The `pgx` driver is the only direct dependency.

## Planned

Studio, CLI and SDK clients will call one versioned API, which will authorize each request through GoreeCloud Identity and then use private adapters for PostgreSQL, PostgREST, schema metadata and recovery. Each product keeps ownership of its data. SQLite clients will synchronize through Open Sync. Engine ports will stay private.
