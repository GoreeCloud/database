# Integrations

## GoreeCloud platform systems

All six apply. None is complete, so this project cannot reach Anchor.

| System | Purpose here | State |
| --- | --- | --- |
| GoreeCloud UI | Database Studio design and accessibility | Planned |
| GoreeCloud Mesh | API registration and orchestration, never direct engine ports | Planned |
| GoreeCloud Identity | Authorization of every remote request | Built into the data API with Identity's own module; tested with a disposable copy of its engine, not with the running service |
| Open Sync | Offline SQLite clients and conflict handling | Planned |
| Wardveil | Vulnerability and security monitoring | Planned |
| GoreeShield | Data classification, consent, retention and deletion | Planned |

The data API follows Identity's [service access token contract](https://github.com/GoreeCloud/identity/blob/main/docs/SERVICE-ACCESS-TOKENS.md): audience `database-api`, scopes `database.rows.read` and `database.rows.write`, and an online check for every request. The founder approved the scopes on December 22, 2026. GoreeCloud Identity runs since December 23, 2026. The API and one test program are in its [reviewed list](https://github.com/GoreeCloud/identity/blob/main/deploy/apps.json), but not registered yet. The test's client records come from Identity's own generator.

The administration API has its own service name, `databaseadmin-api`, and the scopes `databaseadmin.projects.read` and `databaseadmin.projects.write`, approved on December 23, 2026. It is switched off. For the commands, the engine file on the operator's own machine is the only authority. The tool refuses any environment except `synthetic-development`.

## Third-party components

| Component | Version | Use |
| --- | --- | --- |
| PostgreSQL | 18.7 or later 18 release | Engine, operated separately and not bundled |
| pgx | 5.13.0 | Go driver |
| go-jose | 4.1.9 | Token signatures, inside Identity's module |
| pgBackRest | 2.60.2; 2.59.3 at least | Backup and restore, inside the engine image |

Reviews and decisions are in [IMPORTS.md](../IMPORTS.md).
