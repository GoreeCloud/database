# GoreeCloud Database

Your data. Your infrastructure. Your control.

GoreeCloud Database is a self-hosted PostgreSQL platform for personal and family applications. It gives each application its own isolated database, separate roles, and short-lived passwords.

**Status: development.** It runs only against a disposable, synthetic engine on the same machine. Do not store real data in it. There is no release, no deployment, and no Anchor status.

## What works today

`gc-database` creates isolated project databases, checks them for drift, issues and revokes passwords, and removes empty projects. See [implemented features](docs/IMPLEMENTED%20FEATURES.md) for the evidence and limits. The web Studio, data APIs, backup and all platform integrations are [planned](docs/PLANNED%20FEATURES.md), not built.

## Test it

You need Linux, Docker, and Go 1.27.5 or later.

```sh
go test ./...            # unit tests; no engine needed
scripts/engine-test.sh   # all tests on a disposable PostgreSQL 18.7
```

The script starts PostgreSQL with no network, in memory, behind a private Unix socket, and removes it at the end.

## Use the CLI

Show the planned names without any connection:

```sh
go run ./cmd/gc-database plan family_notes
```

Every other command needs a private engine file (mode 0600) that you create:

```json
{
  "environment": "synthetic-development",
  "host": "/absolute/path/to/socket-directory",
  "port": 5432,
  "user": "gc_provisioner",
  "password_file": "/absolute/path/to/provisioner.password"
}
```

1. As the engine superuser, run [`deploy/bootstrap.sql`](deploy/bootstrap.sql) once.
2. Check the engine: `gc-database preflight --engine engine.json`
3. Create the catalog: `gc-database init --engine engine.json`
4. Create a project: `gc-database provision --engine engine.json --operation "$(uuidgen)" family_notes`

Keep the operation ID. If a command fails or is interrupted, send the same ID again and it continues. Run `gc-database help` for every command and exit code.

## Documents

[Architecture](ARCHITECTURE.md) · [Security](SECURITY.md) · [Roadmap](docs/ROADMAP.md) · [Integrations](docs/INTEGRATIONS.md) · [Objectives](docs/COMPETITIVE-OBJECTIVES.md) · [Changes](docs/CHANGELOGS.md) · [Import candidates](IMPORTS.md) · [Contributing](CONTRIBUTING.md)

Licensed under [Apache 2.0](LICENSE). Dependencies keep their own licenses; see [third-party notices](THIRD-PARTY-NOTICES.md).
