# Competitive objectives

Supabase is the main reference for a modular PostgreSQL backend. Nhost, Appwrite, PocketBase and Hasura are secondary references. No parity or advantage over any of them has been measured.

| Objective | Measure | Now |
| --- | --- | --- |
| Isolation that is proven | Denial tests across projects, in CI | Passing on a synthetic engine |
| Safe interruption | Resume from every step | Passing on a synthetic engine |
| Restores that are proven | Independent restore with measured time and data loss | Passing in CI with synthetic data; see [results](RECOVERY.md#results) |
| Portable data | Export and import round trip | Not started |
| Low operating effort | Time from a clean host to a verified project | Not measured |
| No lock-in | No required hosted service, subscription or advertising | True by design |
