# Changelogs

## Unreleased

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
