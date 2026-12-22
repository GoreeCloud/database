# Planned features

Nothing on this page is built. Order and gates are in the [roadmap](ROADMAP.md).

| Feature | Depends on | Accepted when |
| --- | --- | --- |
| Backup messages | A GoreeCloud notification service | A missed or failed backup sends a message without a login |
| Data API for real applications | A running Identity service, a registered client, a gateway | The API tests pass against the running Identity service |
| Safe updates in the data API | Data API | A change to a row that someone else changed first is refused |
| Retention for the change record | GoreeShield | Old entries are removed by a tested rule |
| Remote administration API | Identity | Missing, expired and wrong-scope tokens are refused |
| Database Studio | GoreeCloud UI contract | Keyboard and screen-reader workflows pass on the real interface |
| Portable export and import | Control plane | A round trip returns identical data |
| Quotas and usage limits | Control plane | A project over its limit cannot affect another project |
| Local-first bridge | Open Sync | Offline conflicts resolve without data loss |
| Realtime events, vector search, pooling | Core API | A measured need exists |

Later candidates: visual policy testing, schema suggestions, sanitized database branches, a privacy center and a migration assistant. Suggestions must work with local models, and every essential function must work without AI. Object storage, GraphQL and functions need a separate decision.
