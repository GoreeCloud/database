# Encrypted storage

**Not in use yet.** The options are tested on made-up disks with made-up data. The development engine still keeps its files unencrypted.

## What it protects

| Someone has | Protected? |
| --- | --- |
| The disk, an old disk, or a copy of it | Yes, if the key is not on it |
| A copy of the disk, started as a second server that can reach the key | Only if the key needs a person, or if someone notices in time |
| Control of the running server | No. The data is open while the engine runs |

Encrypted backups do not help here on their own: the engine's server also holds their key.

## The options

[`scripts/storage-test.sh`](../scripts/storage-test.sh) ran PostgreSQL 18.7 on each one, on a disposable hosted machine with Linux 7.0, on December 26, 2026.

| | Plain ext4 | fscrypt | LUKS | gocryptfs |
| --- | --- | --- | --- | --- |
| Changes a second, 8 programs | 2,288 | 2,506 | 2,378 | 1,363 |
| Changes a second, 1 program | 647 | 636 | 670 | 420 |
| Reads a second, 8 programs | 30,496 | 34,374 | 33,531 | 16,273 |
| Three power cuts while writing | Nothing lost | Nothing lost | Nothing lost | Nothing lost |
| What a copy of the disk shows | Everything | Sizes, times and number of files | Nothing | Sizes, times and number of files |
| No key, or a wrong key | - | The engine does not start | The engine does not start | The engine does not start |
| Needs an administrator | - | Once, to prepare it | After every restart | Once, to prepare it |

Each speed is one run of 20 seconds on a shared machine, so small differences mean nothing. gocryptfs is clearly slower. The other two cost nothing that this test can measure.

Not chosen for testing:

- **Encryption inside PostgreSQL** needs a changed PostgreSQL build, because version 18 has none of its own.
- **Encryption in the application** protects even against the server, but the server can then not search or sort. An application can add it for single items.
- **Encryption by the hosting company** leaves the key with that company.

## Proposed design

1. **fscrypt, in its own file system.** It is as fast as LUKS here, and opening it needs no administrator. A separate file system leaves the server's own one unchanged, so removing it is simple.
2. **Everything that reveals data goes inside:** the engine's files, the backup key and all passwords. The backup repository is encrypted already and stays outside.
3. **The engine starts only after the storage is open.** Docker must not start it by itself, for the reason under [Swap](#swap).
4. **A new backup key and new passwords** come with the move, because deleted files can remain readable on a disk. This happens before the first real data.

Losing the storage key loses no backup. A new engine can be restored with the backup key.

## Where the key comes from

The key must not be on the server's own disk. Two ways are possible:

| | Another machine gives it | A person types it |
| --- | --- | --- |
| After a restart | The database opens by itself, if the other machine is on | The database stays closed until someone types the key |
| A stolen disk | Closed | Closed |
| A copy of the disk, started with the server's own network login | Opens, until its access is removed. Every opening must send a message | Closed |

The first way uses [Tang and Clevis](https://github.com/latchset/clevis). The other machine never receives the key and never stores it. The test shows that the storage opens while that machine answers, stays closed while it is off, and stays closed for good once its keys are deleted.

Clevis had security fixes in late 2026 (CVE-2026-109968 to 109971, and 109976). They concern smart cards, which this design does not use. Install a fixed version anyway as soon as the distribution has one.

## Other places that data can leak to

### Swap

The server's swap space is not encrypted, so the engine must not use it. `memswap_limit` equal to `mem_limit` forbids it.

**Found on December 26, 2026:** Docker 28.5.2 did not apply that limit to containers that it started together with the server, and 17 MB of the engine's memory was in swap. Containers started or restarted later have the limit. The cause inside Docker is not known. To check, this must print `0`:

```sh
cat "/sys/fs/cgroup/system.slice/docker-$(docker inspect -f '{{.Id}}' goreecloud-database-development-engine).scope/memory.swap.max"
```

To repair it without a restart: `docker update --memory 768m --memory-swap 768m goreecloud-database-development-engine`. Memory that is already in swap stays there until the engine restarts.

### The log

By default, PostgreSQL copies a value that causes an error into its log, and Docker keeps that log outside the engine's storage. [`deploy/bootstrap.sql`](../deploy/bootstrap.sql) turns this off, and `preflight` refuses an engine that does it.

### An empty engine

If the storage is closed, Docker could create an empty folder in its place, and PostgreSQL would start a new, empty engine. The compose file forbids that.

## Limits of the test

- The disks are files. A power cut is a copy of such a file at one instant, with everything that the disk had received. A disk that loses its own cache is not tested.
- The other machine is a program on the same machine. The private network between two servers is not tested.
- The test uses Ubuntu's tools, not those of Debian 13.
