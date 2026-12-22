# Backup and recovery

**Synthetic data only.** This procedure is proven on disposable engines. It has not been used with real data, and no backup storage is qualified yet.

A backup covers the whole engine: every project, every role and the control catalog. To get one project back, restore the engine somewhere else and copy that project out.

## Before you start

- Build the engine image: `docker build -t gc-database-engine deploy/engine`. It is PostgreSQL 18.7 with pgBackRest 2.60.1, for Linux x86-64.
- Run [`deploy/bootstrap.sql`](../deploy/bootstrap.sql), then [`deploy/engine/backup-role.sql`](../deploy/engine/backup-role.sql).
- Mount the repository at `/backup`, on a different disk from the engine's data.
- Mount a private directory at `/run/secrets` with:
  - `pgbackrest.d/key.conf`: the encryption key. Create it once with `gc-recovery new-key`.
  - `backup.pgpass`: one line, `*:*:*:gc_backup:PASSWORD`, mode 0600.
- Start the engine with `archive_mode=on`, `archive_timeout=60` and `archive_command='pgbackrest --stanza=gc archive-push "%p"'`.

> **Keep a copy of the encryption key away from the backups.** Without the key, no one can read them. With the key and the repository, anyone can.

[`scripts/recovery-drill.sh`](../scripts/recovery-drill.sh) shows every mount and option in use.

## Make backups

Run these inside the engine container:

| Command | Use |
| --- | --- |
| `gc-recovery setup` | Once, to create the repository and test archiving |
| `gc-recovery backup full` | Weekly, for example. The two newest full backups are kept |
| `gc-recovery backup incr` | Daily, for example |
| `gc-recovery verify` | Any time, to check every file in the repository |
| `gc-recovery status` | Any time, to list the backups as JSON |

Nothing here runs on a schedule by itself.

## Undo a mistake

Restore to a moment before the mistake, on a separate engine. The original keeps running.

1. Run `gc-recovery restore --time 2026-12-22T09:30:00Z` in a new container, with an empty data directory and the repository mounted read-only.
2. Start that engine without the archive options.
3. Check it: `gc-database verify --engine restored.json PROJECT`.
4. Copy the data you need back to the original.

A time before the first backup, or within the second in which it ended, is refused. If the time is after the last archived change, the engine stops instead of starting. Choose another time.

## Replace a lost engine

1. Make sure that the old engine is stopped for good. Two engines must never archive into one repository.
2. Run `gc-recovery restore` with an empty data directory.
3. Start the engine with its usual archive options.
4. Run `gc-database verify` for every project.
5. Send any unfinished operation again with the same operation ID.
6. Run `gc-recovery backup full`.

Changes made after the last archived WAL file are lost. `archive_timeout` limits that time.

## Results

`scripts/recovery-drill.sh`, development VPS, 2026-12-22:

| Measure | Result |
| --- | --- |
| Data in the engine | 110 MB |
| Time to replace a destroyed engine | 2.5 s |
| Changes lost, with `archive_timeout=5` | 4.0 s |

These numbers are for a small engine on a local disk. Measure again on the real hardware. With `archive_timeout=60`, expect to lose up to about a minute.
