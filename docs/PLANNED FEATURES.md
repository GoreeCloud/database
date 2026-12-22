# Planned features

Nothing on this page is built. Order and gates are in the [roadmap](ROADMAP.md).

| Feature | Depends on | Accepted when |
| --- | --- | --- |
| Versioned migrations per project | Control plane | A failed migration leaves the schema unchanged; an altered migration is refused |
| Backup and point-in-time restore | Qualified pgBackRest | An independent restore matches the source, with measured recovery time |
| Automatic data API | Qualified PostgREST, Identity | Row-level security denies access across users and projects |
| Remote administration API | Identity | Missing, expired and wrong-scope tokens are refused |
| Database Studio | GoreeCloud UI contract | Keyboard and screen-reader workflows pass on the real interface |
| Portable export and import | Control plane | A round trip returns identical data |
| Quotas and usage limits | Control plane | A project over its limit cannot affect another project |
| Local-first bridge | Open Sync | Offline conflicts resolve without data loss |
| Realtime events, vector search, pooling | Core API | A measured need exists |

Later candidates: visual policy testing, schema suggestions, sanitized database branches, a privacy center and a migration assistant. Suggestions must work with local models, and every essential function must work without AI. Object storage, GraphQL and functions need a separate decision.
