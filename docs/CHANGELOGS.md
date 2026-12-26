# Changelogs

## Unreleased

### 2026-12-26: encrypted storage, tested

- Added [a comparison](STORAGE.md) of three ways to encrypt the engine's storage, with a test that runs on disposable machines. No engine uses one yet.
- The engine's log no longer holds stored values. `preflight` refuses an engine that logs them, so an existing engine needs `scripts/start-development-engine.sh` once before the new tool accepts it.
- The engine does not start if one of its folders is missing. Before, Docker would have made an empty one.

### 2026-12-26: many changes at once

- `POST` with a JSON list adds, changes and removes up to 200 rows in one request. Every change has its own result, base and entry in the record of changes. Limits count rows, so that one person's upload does not slow down others.
- A change in a list can name values that the row must still have, instead of a version.
- The [sync pattern](SYNC.md) uses it. A first upload of 50,000 items took about 4 minutes instead of about 42.

### 2026-12-26: items on several devices

- Added [a tested pattern](SYNC.md) and an example migration for applications that keep a person's items the same on several devices, also offline. The tests simulate devices with broken connections, conflicts, deletions and a restored backup.
- The data API can list rows in the order of another column, if a unique index makes that safe.

### 2026-12-25: the data API runs beside Identity

- Added `scripts/check-data-api.py`. It uses a running data API the way a program does, with made-up data, and reports the first thing that is wrong.
- The whole-path test now registers the API and that test program with Identity's own installer, and runs the check.
- The data API runs on one server, registered at the running GoreeCloud Identity, with synthetic data and one test program. Its weekly login renewal is on.

### 2026-12-23: the data API as a container

- Added `deploy/api` and `scripts/start-data-api.sh`. The container reaches GoreeCloud Identity over Identity's private network for services. It is not running anywhere.
- Added `gc-database renew`, and a weekly timer for it that nothing has turned on. The data API reads its login file for each new connection, so a renewal needs no restart. A login that was turned off stays off.
- Added `gc-database probe`, which reports whether an API answers.
- Fixed: after a crash, an API refused to start because its old socket was still there. It now takes a lock, and removes a leftover socket only when no process uses it.
- Added `scripts/whole-path-test.sh`. It installs Identity in production mode, a web server, an engine and the container, and tests them together.

### 2026-12-23: pgBackRest 2.60.2

- The engine image now has pgBackRest 2.60.2. Its fixes include a backup check that could time out on PostgreSQL 17 and later. It restored a backup that 2.60.1 had made, and the recovery drill passed.
- To update a running engine: build the image, set it as `image` in the backup configuration, and run `scripts/start-development-engine.sh`.

### 2026-12-23: tested with Identity's own build and passkeys

- Both APIs are now tested with the account rules that the founder approved for GoreeCloud Identity: real Chromium, a simulated passkey device, recovery codes and no password grant. This runs on every pull request.
- Added `scripts/build-identity.sh`, which builds Identity's own server at the tested commit. Both APIs passed with it. A separate workflow repeats this when that commit changes.

### 2026-12-23: administration API, switched off

- Added `serve-admin`: named people can list projects, create one, turn off a login and remove an empty project. See [Administration API](ADMIN-API.md).
- Added catalog migration 0003. Run `init` once after the update; records are kept.
- Fixed: a refused `rollback` left a project unmanaged if anything in it differed from the plan. It now gets back the state it had. No data was at risk.
- `prune` also removes old entries from the record of administration.
- Fixed the recovery drill: it measured time with the clock of the day. A hosted machine set that clock back during a run, the drill got a negative duration, and it failed. It now uses the time since the machine started.

### 2026-12-23: administration API design

- Added the [design](ADMIN-API.md) and its safety rules. Nothing in it is built.

### 2026-12-23: speed

- Added `scripts/load-test.sh` and the first [results](DATA-API.md#speed).
- Fixed the guide's example: it lacked an index on the owner, which made some lists more than 20 times slower.

### 2026-12-23: retention, limits and key sign-in

- Added `prune`: removes entries older than one year from each project's record of changes, with a daily timer.
- The data API limits the requests of each application, and of each person through Identity's module.
- **Breaking:** the data API signs in to Identity with a key. `key_file` replaces `secret_file`. No server used the old setting.
- Updated GoreeCloud Identity's access-token module and added `golang.org/x/time` for the limiter.

### 2026-12-22: row versions

- The data API gives each row a version in the `ETag` header. **Breaking:** `PATCH` and `DELETE` now need `If-Match` with that version, or `*`. No application uses the API yet.

### 2026-12-22: development engine

- Added `scripts/start-development-engine.sh` and `deploy/engine/compose.yaml`: one long-running engine for synthetic data, with no network, a memory limit and continuous encrypted backups.
- Recorded the approval of the scopes `database.rows.read` and `database.rows.write`.

### 2026-12-22: steadier recovery drill

- The drill now measures how long provisioning takes, aims earlier after a kill that came too late, and goes on until at least four of eight or more kills have interrupted the work. Before, fixed delays could miss it on a fast machine.

### 2026-12-22: Identity engine test

- Added `scripts/identity-test.sh` and a hosted check. It runs the data API with a disposable Keycloak 26.8.4 and client records from GoreeCloud Identity's generator.

### 2026-12-22: data API

- Added `serve`: a data API on a private Unix socket. See [Data API](DATA-API.md).
- Added an `api` role and a change record to every project. **Breaking:** projects made by an earlier build lack them. Roll them back and provision them again. No earlier build was released.
- Raised the connection limit of a project database from 24 to 36 to make room for the API.
- Added GoreeCloud Identity's access-token module.
- Decided not to adopt PostgREST or Postgres Meta.
- Fixed a timing fault in the recovery drill that could report a failure after a correct result.

### 2026-12-22: backup operations

- Added `gc-database-backup`: scheduled backups, checked copies to other storage, automatic test restores, and a status report for late or failed work.
- Added systemd timers and an example configuration. Nothing is installed or enabled by default.
- A storage error during a copy is now reported by name, and the next copy continues.

### 2026-12-22: backup and recovery

- Added an engine image with pgBackRest 2.60.1 and the guarded `gc-recovery` command.
- Added a backup role that is not a superuser.
- Added a recovery drill to hosted CI. It kills engines during provisioning, restores to a chosen time, and replaces a destroyed engine.
- Added the [backup and recovery](RECOVERY.md) procedure.

### 2026-12-22: project migrations

- Added `migrate` and `history`.
- Added a `deploy` role and a `gc_meta` schema to every project. **Breaking:** projects made by an earlier build lack them. Roll them back and provision them again. No earlier build was released.
- Added catalog migration 0002. Run `init` once to upgrade an existing catalog; its records are kept.
- A command that waits too long for another operation is now refused with a clear message.
- Tests now run one package at a time, because some weaken the shared engine on purpose.

### 2026-12-22: durable control plane

- Added a control catalog with name reservation and resumable operations.
- Added `preflight`, `init`, `provision`, `verify`, `status`, `issue`, `revoke` and `rollback`.
- Added tests on a disposable PostgreSQL 18.7 engine, run in hosted CI.
- Added the `pgx` 5.13.0 driver.
- Security: engines that let every role connect to a shared database are refused.
- Reorganized the documents into the standard GoreeCloud set.

### 2026-12-22: planner corrections

- Fixed: project names `control` and `provisioner` collided with platform names. Both are now reserved.
- Security: moved to Go 1.27.5 for its standard-library fixes and refreshed pinned actions.

### 2026-12-13: foundation

- Added the independent documentation baseline and the offline planner.
