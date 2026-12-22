# Roadmap

No dates are set. Open work is tracked in the private GoreeCloud Task Projects records.

1. **Foundation: done.** The planner is done. PostgREST and Postgres Meta were reviewed and not adopted; see [dependency decisions](../IMPORTS.md).
2. **Durable control plane: working on a synthetic engine.** Reservation, provisioning, migrations, verification, passwords and rollback are done. It recovers when the engine is killed.
3. **Recovery before real data: in progress.** Encrypted backup, restore, copies and test restores are proven with synthetic data. Daily use on a running engine is open.
4. **Authorized API: working with a disposable Identity engine.** The data API is built and tested on a private socket. Approved scopes, a registered client, a test with the running Identity service, and a gateway are open. The administration API is not started.
5. **Database Studio.** Needs a qualified GoreeCloud UI contract.
6. **Advanced services.** Realtime, vector search and pooling, each after a measured need.
7. **Release qualification.** All six platform integrations, performance and failure tests, a supply-chain audit, and founder acceptance.
