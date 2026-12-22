# Import register — development

In use as an unmodified Go module dependency: pgx v5.13.0 (MIT), pinned by `go.sum`. Reviewed 2026-12-22: no known vulnerability in govulncheck or the GitHub advisory database at this version. See [third-party notices](THIRD-PARTY-NOTICES.md).

In use in the engine image, unmodified: pgBackRest v2.60.1 (MIT), installed from the PostgreSQL project's package archive and pinned by SHA-256 in `deploy/engine/Dockerfile`. Reviewed 2026-12-22:
* The maintainer archived the project on April 27, 2026. Sponsors funded it again on May 18, and releases have continued since. One person still writes most of the code, so check its status before each upgrade.
* Version 2.59.3 fixed possible weak encryption keys. `gc-recovery` refuses older versions.
* Version 2.60.2 was released on December 21, 2026 and is not packaged yet. It has no security fixes. Upgrade when the package is available.
* Barman (GPL 3.0) and WAL-G (Apache 2.0) are the alternatives if the project stops again.

Candidate, not imported or qualified:
* PostgREST v16.8, https://github.com/PostgREST/postgrest, commit c1ea2f684ac2a8c7b7820a3462bc0e2fcef6f11f. MIT LICENSE and cabal metadata agree. Source, tests, lock files and build dependencies need isolated review and build; Haskell tooling not available on reviewed host.
* Supabase Postgres Meta v1.1.1, https://github.com/supabase/postgres-meta, commit bb16f75c7dd89fe59130594f658483decf03bd65. Apache 2.0 LICENSE conflicts with package MIT field; reconcile before redistribution. Explicitly privileged and unauthenticated as standalone. Requires trusted authorization boundary; audit credentials, SQL, telemetry, dependencies and scripts before execution.
* PostgreSQL, PgBouncer, Realtime, pgvector: qualify compatible pinned releases and notices. Storage, GraphQL and Edge Runtime conditional. No imported source in this baseline. No Supabase Studio, marketing assets or hosted billing. Preserve upstream notices, build boundaries, tests and security functions.

Source classification remains intended Rebranded Import; actual lineage must be verified. No floating release or unreviewed install scripts.
