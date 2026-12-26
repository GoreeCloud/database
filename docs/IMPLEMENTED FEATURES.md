# Implemented features

Development state. Nothing here is released or deployed. Tested on Linux x86-64 with PostgreSQL 18.7 and synthetic data. Other platforms are untested.

| Feature | Evidence |
| --- | --- |
| Offline plan of a project's names | Unit tests |
| Engine preflight that refuses unsafe engines | Unit and engine tests |
| Isolated database and six roles per project | Engine tests check allowed and denied statements, with the exact error code for each denial |
| Separation between projects | Engine tests try every login role against another project and all shared databases |
| Repeatable operations | Engine tests replay an ID, reuse it wrongly, and send six requests at once |
| Recovery after interruption | Engine tests lose the process after each provisioning, migration and rollback step, then resume |
| Versioned migrations | Engine tests cover order, seven kinds of failure, edited files, lost runs, four runs at once, and tampered history |
| Migrations confined to their project | Engine tests try eleven ways out and require a privilege denial for each |
| Catalog upgrade | Engine test upgrades an older catalog and keeps its records |
| Drift report | Engine tests make ten unwanted changes and check that each is reported |
| Rollback of empty projects only | Engine tests refuse active sessions, stored data and many other kinds of object, and confirm the data survives |
| Expiring passwords with rotation and revocation | Engine tests; the password verifier is checked against the RFC 7677 example |
| Data API on a private socket | Engine tests read, add, change, remove, filter and page rows |
| Token checks for every request | Engine tests refuse 11 kinds of bad token and three wrong scopes, and refuse everything while Identity is down. Identity is a stand-in |
| Passkeys and Identity's account rules, for both APIs | Real Chromium with a simulated passkey device, on Identity's engine on every change and on Identity's own build when its tested commit changes |
| Real sign-ins and ended access | A test with a disposable Keycloak 26.8.4, the engine that GoreeCloud Identity is built on: two people sign in, and a revoked token, a sign-out and a disabled account each stop the next request |
| Separate rows for each person | Engine tests cover reads, changes, deletes, planted owners, another project, and 60 mixed requests on shared connections |
| No silent overwriting | Engine tests send eight changes at once from one version, five times, and make one writer wait for another. One change wins each time, and the others are told |
| Limits on requests | Engine tests show that one busy application, or one busy person, is held back while others are served |
| One-year record of changes | Engine tests check both sides of the limit, more than one batch, a failing project, and that project code cannot run as the service |
| Measured speed | `scripts/load-test.sh` on 100,000 rows. Hosted CI runs a short version to check the answers, not the times |
| Administration API, switched off | Engine tests cover who may use it, plans, new sign-ins, limits, a stolen token and nine interruptions; see [the list](ADMIN-API.md#checked-so-far) |
| Many changes in one request | Every kind of refusal between saved changes, rows of other people, limits by rows, an engine that stops in the middle; 50,000 items measured |
| Pattern for items on several devices | Simulated devices edit offline, lose answers, conflict, delete, and meet a restored backup; no word is lost. No application uses it yet |
| Data API as a container beside Identity; running on one server with synthetic data | A test with a real, disposable installation of Identity: registered with Identity's own installer, own rows only, 2,000 requests at 100 a second, a crash, Identity out of reach, and a program turned off |
| A login is renewed while the data API runs | Engine tests end every connection after each of three renewals; an interrupted renewal is repaired, and a login that was turned off stays off |
| Only declared tables | Engine tests try 21 names, including system tables, views and tables without row-level security |
| Record of each change | Engine tests check caller, action and key, and that the API cannot read or alter the record |
| No stored values in the engine's log | Engine tests cause five kinds of error with a marker, and search the log for it |
| Encrypted backup and WAL archiving | The drill checks that every repository file is encrypted, and that damage is found |
| Restore to a chosen time | The drill brings back a dropped table on a separate engine, without later changes |
| Exact restore | The drill compares a full dump of both engines, including roles and grants |
| Recovery from a killed engine | The drill kills PostgreSQL at eight or more moments during provisioning; every project completes |
| Replacement of a destroyed engine | The drill measures recovery time and lost changes; see [results](RECOVERY.md#results) |
| Copies on other storage | Eleven tests cover wrong, missing, full and failing drives, unfinished backups, expiry, and suspicious sources |
| Long-running development engine | Started by a repeatable script on one server, with synthetic data |
| Automatic test restore | The drill restores from the copy, verifies every project, and refuses a damaged copy or a wrong key |

## Limits

- The drill kills the engine process. The [storage test](STORAGE.md#limits-of-the-test) simulates power cuts, but not a disk that loses its own cache.
- The backup schedule has only just started on one development engine. `status` reports problems; nothing sends a message yet.
- The data API has further [limits](DATA-API.md#limits).
- Recovery and the data API have been [measured](DATA-API.md#speed) on one server. Direct queries have not.
- See [known security limits](../SECURITY.md#known-limits).
