# Backup and recovery

**Synthetic data only.** This procedure is proven on disposable engines. It has not been used with real data. One development engine uses it on a schedule.

A backup covers the whole engine: every project, every role and the control catalog. To get one project back, restore the engine somewhere else and copy that project out.

## Where backups live

| Copy | Place | Protects against |
| --- | --- | --- |
| Repository | The engine's own server | Mistakes and a broken engine. It keeps working when other storage is offline |
| First copy | A drive on another machine, updated every five minutes | Loss of the engine's server |
| Second copy | A folder that the engine's server cannot reach | An intruder on that server |

All three hold the same encrypted files. If both copies are on one drive, losing that drive leaves only the engine and its own repository, so replace the drive at once.

## Run a development engine

[`scripts/start-development-engine.sh`](../scripts/start-development-engine.sh) does everything in the next section. It is safe to repeat, and never replaces a password, a key or data.

1. Build the tool: `go build -trimpath -o ~/.local/bin/gc-database ./cmd/gc-database`
2. Build the image: `docker build -t gc-database-engine:18.7-2.60.2 deploy/engine`
3. Make the encryption key, and save a copy in your password vault:

   ```sh
   (umask 077; mkdir -p ~/.config/gc-database-backup/secrets/pgbackrest.d
    docker run --rm --network none --entrypoint gc-recovery gc-database-engine:18.7-2.60.2 new-key \
      > ~/.config/gc-database-backup/secrets/pgbackrest.d/key.conf)
   ```

4. Run `scripts/start-development-engine.sh`. It prints the engine file to use with `gc-database`.
5. Continue with [scheduled backups](#run-backups-on-a-schedule).

Stop it with `docker stop goreecloud-database-development-engine`. The data stays in `~/.local/share/goreecloud/database-development`.

## Before you start

- Build the engine image: `docker build -t gc-database-engine deploy/engine`. It is PostgreSQL 18.7 with pgBackRest 2.60.2, for Linux x86-64.
- Run [`deploy/bootstrap.sql`](../deploy/bootstrap.sql), then [`deploy/engine/backup-role.sql`](../deploy/engine/backup-role.sql).
- Mount the repository at `/backup`.
- Mount a private directory at `/run/secrets` with:
  - `pgbackrest.d/key.conf`: the encryption key. Create it once with `gc-recovery new-key`.
  - `backup.pgpass`: one line, `*:*:*:gc_backup:PASSWORD`, mode 0600.
- Start the engine with `archive_mode=on`, `archive_timeout=60` and `archive_command='pgbackrest --stanza=gc archive-push "%p"'`.

> **Save the encryption key in your password vault before the first backup.** Without the key, no one can read the backups. With the key and the repository, anyone can.
>
> If the vault runs on the same server as the engine, losing that server takes both. The vault then needs its own backup elsewhere, and its recovery passphrase must be kept outside the vault, on paper for example.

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

## Run backups on a schedule

[`deploy/backup/gc-database-backup`](../deploy/backup/gc-database-backup) runs on the engine's host. It needs Python 3.11, Docker and no other package.

1. Copy the tool to `~/.local/bin` and [`config.example.json`](../deploy/backup/config.example.json) to `~/.config/gc-database-backup/config.json`, mode 0600. Fill in your own paths and drive.
2. Claim an empty folder on the backup drive: `gc-database-backup --config FILE enroll`.
3. Run `backup-full`, then `test-restore`, by hand.
4. Prove the saved key: save the vault's copy to a private file, run `test-restore --key FILE`, then delete the file.
5. Copy the [systemd units](../deploy/backup/systemd) to `~/.config/systemd/user` and enable the four timers.
6. Run `gc-database-backup --config FILE status` at login, or from any monitor. It exits 1 and says why when a backup, a copy or a test restore is late or failed.

| Timer (server time) | Work |
| --- | --- |
| Every 5 minutes | `copy` |
| Monday to Saturday, 02:17 | `backup-incr`, then `copy` |
| Sunday, 02:17 | `backup-full`, then `copy` |
| Sunday, 05:17 | `test-restore` |

For the second copy, run `enroll` and a `copy` timer on the machine that holds the drive. Use the first copy as `repository`, and a folder that the engine's server cannot reach.

The copy stops, and changes nothing, when:

- the drive is missing, is a different drive, or is nearly full;
- the folder is not the one that was enrolled;
- a finished backup file changed, or most files disappeared from the source.

A stop is reported by `status`. Find the cause before you do anything else: the copy may be the last good one.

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

If the server is gone too, use a copy: make a new repository folder, copy the files from the drive into it, leave out `gc-database-backup.json`, and mount it at `/backup`.

Changes made after the last archived WAL file are lost. From a copy, add the time since the last `copy`. `archive_timeout` limits that time.

## Results

`scripts/recovery-drill.sh`, development VPS, 2026-12-22:

| Measure | Result |
| --- | --- |
| Data in the engine | 110 MB |
| Time to replace a destroyed engine | 2.5 s |
| Changes lost, with `archive_timeout=5` | 4.0 s |

These numbers are for a small engine on a local disk. Measure again on the real hardware. With `archive_timeout=60`, expect to lose up to about a minute.
