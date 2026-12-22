# Integrations

## GoreeCloud platform systems

All six apply. None is implemented, so this project cannot reach Anchor.

| System | Purpose here | State |
| --- | --- | --- |
| GoreeCloud UI | Database Studio design and accessibility | Planned |
| GoreeCloud Mesh | API registration and orchestration, never direct engine ports | Planned |
| GoreeCloud Identity | Authorization of every remote request | Planned; blocks the API |
| Open Sync | Offline SQLite clients and conflict handling | Planned |
| Wardveil | Vulnerability and security monitoring | Planned |
| GoreeShield | Data classification, consent, retention and deletion | Planned |

Until Identity is qualified, the engine file on the operator's own machine is the only authority. The tool refuses any environment except `synthetic-development`.

## Third-party components

| Component | Version | Use |
| --- | --- | --- |
| PostgreSQL | 18.7 or later 18 release | Engine, operated separately and not bundled |
| pgx | 5.13.0 | Go driver |
| pgBackRest | 2.60.1; 2.59.3 at least | Backup and restore, inside the engine image |

Candidates that are not used yet are in [IMPORTS.md](../IMPORTS.md).
