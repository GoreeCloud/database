# GoreeCloud Database

Your data. Your infrastructure. Your control.

GoreeCloud Database is a self-hosted PostgreSQL platform for personal and family applications. It gives each application its own isolated database, separate roles, and short-lived passwords.

**Status: development.** It runs only against a disposable, synthetic engine on the same machine. Do not store real data in it. There is no release, no production deployment, and no Anchor status.

## What works today

`gc-database` creates isolated project databases, applies versioned migrations, checks for drift, issues and revokes passwords, and removes empty projects. See [implemented features](docs/IMPLEMENTED%20FEATURES.md) for the evidence and limits. Encrypted backup and point-in-time recovery work in a [tested procedure](docs/RECOVERY.md). A [data API](docs/DATA-API.md) serves declared tables on a private socket, with access decided per person; it runs with synthetic data, registered at the running GoreeCloud Identity. An [administration API](docs/ADMIN-API.md) is built and switched off. The web Studio and the other platform integrations are [planned](docs/PLANNED%20FEATURES.md), not built.

## Test it

You need Linux, Docker, and Go 1.27.5 or later.

```sh
go test ./...            # unit tests; no engine needed
scripts/engine-test.sh   # all tests on a disposable PostgreSQL 18.7
python3 deploy/backup/test_backup.py  # test the backup copy rules
scripts/whole-path-test.sh # the data API's container with a real installation of Identity
scripts/identity-test.sh   # both APIs with a disposable Identity engine, a browser and passkeys
scripts/load-test.sh       # measure the data API; about two minutes
scripts/recovery-drill.sh  # destroy engines and restore them; about two minutes
```

The scripts start PostgreSQL with no network, behind a private Unix socket, and remove everything at the end. The Identity engine listens only on this machine. The first run downloads images, and the drill builds one.

## Run a development engine

[`scripts/start-development-engine.sh`](scripts/start-development-engine.sh) starts one long-running engine for synthetic data. It has no network, a memory limit and continuous encrypted backups. The [recovery guide](docs/RECOVERY.md#run-a-development-engine) lists the steps.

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
5. Apply schema changes: `gc-database migrate --engine engine.json --operation "$(uuidgen)" --dir migrations family_notes`

Keep the operation ID. If a command fails or is interrupted, send the same ID again and it continues. Run `gc-database help` for every command and exit code.

### Write migrations

Put files named `0001_create_notes.sql`, `0002_add_tags.sql` and so on in one directory. Numbers start at 0001 and have no gaps.

- Each file runs in one transaction. If any statement fails, the whole file is undone and later files do not run.
- Do not edit, rename or remove a file after it was applied. Add a new one instead.
- Do not use `BEGIN`, `COMMIT` or `ROLLBACK`. They are refused.
- Statements that cannot run in a transaction, such as `CREATE INDEX CONCURRENTLY` and `VACUUM`, are not supported.
- To correct a file that failed, edit it and use a new operation ID.

## Documents

[Architecture](ARCHITECTURE.md) · [Security](SECURITY.md) · [Data API](docs/DATA-API.md) · [Administration API](docs/ADMIN-API.md) · [Backup and recovery](docs/RECOVERY.md) · [Encrypted storage](docs/STORAGE.md) · [Roadmap](docs/ROADMAP.md) · [Integrations](docs/INTEGRATIONS.md) · [Objectives](docs/COMPETITIVE-OBJECTIVES.md) · [Changes](docs/CHANGELOGS.md) · [Dependency decisions](IMPORTS.md) · [Contributing](CONTRIBUTING.md)

Licensed under [Apache 2.0](LICENSE). Dependencies keep their own licenses; see [third-party notices](THIRD-PARTY-NOTICES.md).
