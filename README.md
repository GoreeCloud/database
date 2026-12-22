# GoreeCloud Database

Your data. Your infrastructure. Your control.

Independent PostgreSQL-first database and backend-as-a-service platform. Development initiative based on selective Supabase backend imports; no upstream UI. No operational database or engine import is qualified yet.

## Scope
Original Database Studio, CLI, unified API, isolated project databases, automatic data APIs, schema tooling, recovery, realtime, vector search, and local-first integration. No public database administration endpoints, mandatory external hosting or existing-data migration.

See [architecture](ARCHITECTURE.md), [imports](IMPORTS.md), [features](docs/FEATURES.md), [objectives](docs/OBJECTIVES.md), [roadmap](docs/ROADMAP.md), [security](SECURITY.md) and [license](LICENSE).

Development only. Do not connect production data or expose privileged engines. No release or Anchor status.

## Offline development CLI

With Go 1.27.5 or later (1.27.4 lacks six standard-library security fixes): `go test -race ./...`, then `go run ./cmd/gc-database plan family_notes`.
The command emits a non-executable JSON resource preview, with bounded identifiers and distinct roles. It never connects to PostgreSQL or performs a write. Project reservation, authorization, provisioning, database-backed isolation, recovery and all MIPS contracts remain unimplemented.
