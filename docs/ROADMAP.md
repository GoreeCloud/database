# Roadmap

No dates are set. Open work is tracked in the private GoreeCloud Task Projects records.

1. **Foundation: done.** The planner is done. PostgREST and Postgres Meta were reviewed and not adopted; see [dependency decisions](../IMPORTS.md).
2. **Durable control plane: working on a synthetic engine.** Reservation, provisioning, migrations, verification, passwords and rollback are done. It recovers when the engine is killed.
3. **Recovery before real data: in progress.** Encrypted backup, restore, copies and test restores are proven with synthetic data. A development engine now runs on a schedule with synthetic data; a week of clean runs is open.
4. **Authorized API: working with the running Identity service, synthetic data only.** The data API is built and tested on a private socket. The scopes are approved. It is registered at the running Identity service with one test program. A gateway is open. The [administration API](ADMIN-API.md) is built, tested and switched off.
5. **Database Studio.** Needs a qualified GoreeCloud UI contract.
6. **Advanced services.** Realtime, vector search and pooling, each after a measured need.
7. **Release qualification.** All six platform integrations, performance and failure tests, a supply-chain audit, and founder acceptance.
