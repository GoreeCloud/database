# Implemented features

Development state. Nothing here is released or deployed. Tested on Linux x86-64 with PostgreSQL 18.7 and synthetic data. Other platforms are untested.

| Feature | Evidence |
| --- | --- |
| Offline plan of a project's names | Unit tests |
| Engine preflight that refuses unsafe engines | Unit and engine tests |
| Isolated database and five roles per project | Engine tests check allowed and denied statements, with the exact error code for each denial |
| Separation between projects | Engine tests try every login role against another project and all shared databases |
| Repeatable operations | Engine tests replay an ID, reuse it wrongly, and send six requests at once |
| Recovery after interruption | Engine tests lose the process after each provisioning, migration and rollback step, then resume |
| Versioned migrations | Engine tests cover order, seven kinds of failure, edited files, lost runs, four runs at once, and tampered history |
| Migrations confined to their project | Engine tests try eleven ways out and require a privilege denial for each |
| Catalog upgrade | Engine test upgrades an older catalog and keeps its records |
| Drift report | Engine tests make ten unwanted changes and check that each is reported |
| Rollback of empty projects only | Engine tests refuse active sessions, stored data and twelve other kinds of object, and confirm the data survives |
| Expiring passwords with rotation and revocation | Engine tests; the password verifier is checked against the RFC 7677 example |

## Limits

- Interruption tests stop the program between steps. A power loss of the engine itself is not tested.
- No performance measurement exists.
- See [known security limits](../SECURITY.md#known-limits).
