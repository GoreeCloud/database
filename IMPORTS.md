# Dependency decisions

In use as an unmodified Go module dependency: pgx v5.13.0 (MIT), pinned by `go.sum`. Reviewed 2026-12-22: no known vulnerability in govulncheck or the GitHub advisory database at this version. See [third-party notices](THIRD-PARTY-NOTICES.md).

In use in the engine image, unmodified: pgBackRest v2.60.2 (MIT), installed from the PostgreSQL project's package archive and pinned by SHA-256 in `deploy/engine/Dockerfile`. Reviewed 2026-12-22, and again on 2026-12-23 for this version:
* The maintainer archived the project on April 27, 2026. Sponsors funded it again on May 18, and releases have continued since. One person still writes most of the code, so check its status before each upgrade.
* Version 2.59.3 fixed possible weak encryption keys. `gc-recovery` refuses older versions.
* Version 2.60.2 lists only bug fixes, and upstream has published no security advisory. It restored a backup that 2.60.1 had made.
* Barman (GPL 3.0) and WAL-G (Apache 2.0) are the alternatives if the project stops again.

In use as an unmodified Go module dependency: GoreeCloud Identity's `integrations/oidc/accesstoken` at commit b34719f32472 (Apache 2.0). It is first-party and brings go-jose v4.1.9 (Apache 2.0). Reviewed 2026-12-23 with govulncheck.

In use as an unmodified Go module dependency: `golang.org/x/time` v0.16.0 (BSD 3-Clause), the Go project's own rate limiter.

Used only by a test: the official Keycloak 26.8.4 image (Apache 2.0), pinned by digest. It is not distributed.

## Not adopted

**PostgREST v16.8** (MIT), reviewed 2026-12-22. It is maintained and its license is clear. It was not adopted because the API is the product here: GoreeCloud builds its own products, and wrapping another one does not count. It also works from the opposite default, where every table granted to a role is served whether or not row-level security is on. It remains a useful reference for behavior.

**Supabase Postgres Meta v1.1.2**, reviewed 2026-12-22. Its LICENSE file says Apache 2.0 and its package file says MIT, and the project has not resolved this. It runs with full rights and has no sign-in of its own. `gc-database` reads the PostgreSQL catalogs directly instead.

## Not reviewed

PgBouncer, pgvector, and anything for realtime, storage, GraphQL or functions. Each needs a measured need, then a review of its source, license, build and dependencies. No Supabase Studio code, marketing asset or billing code will be used.
