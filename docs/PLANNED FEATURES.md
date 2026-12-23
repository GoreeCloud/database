# Planned features

Nothing on this page is built. Order and gates are in the [roadmap](ROADMAP.md).

| Feature | Depends on | Accepted when |
| --- | --- | --- |
| Backup messages | A GoreeCloud notification service | A missed or failed backup sends a message without a login |
| Data API for real applications | A running Identity service that lets services on the same server reach it at their own rate, a registered client, a gateway | The API tests pass against the running Identity service |
| Remote administration in use | A running Identity service, a gateway, its own system account, founder approval of the version | The [list before switching on](ADMIN-API.md#before-it-is-switched-on) is complete |
| Database Studio | GoreeCloud UI contract | Keyboard and screen-reader workflows pass on the real interface |
| Portable export and import | Control plane | A round trip returns identical data |
| Quotas and usage limits | Control plane | A project over its limit cannot affect another project |
| Local-first bridge | Open Sync | Offline conflicts resolve without data loss |
| Realtime events, vector search, pooling | Core API | A measured need exists |

Later candidates: visual policy testing, schema suggestions, sanitized database branches, a privacy center and a migration assistant. Suggestions must work with local models, and every essential function must work without AI. Object storage, GraphQL and functions need a separate decision.
