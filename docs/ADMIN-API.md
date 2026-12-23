# Administration API

**State: built and tested with synthetic data. It is switched off, and not installed anywhere.** The founder approved its [rules](#approved-rules) on December 23, 2026. It still needs a running Identity service, a gateway, and the founder's approval of the exact version.

It lets an administrator manage projects by signing in, instead of running commands on the server.

## The main rule

**No remote action can read, change or destroy stored data, or hand out a password.** Such actions stay on the server.

So if someone gets past every other protection, the worst they can do is:

- see project names and their state;
- create empty projects, up to a fixed number;
- turn off logins, so that applications stop until new ones are issued on the server;
- remove projects that are already empty.

## Actions

| Action | Where |
| --- | --- |
| List projects; show one project's state, differences from its plan, and migrations | API |
| Create a project | API, confirmed |
| Turn off a login | API, confirmed |
| Remove an empty project | API, confirmed |
| Apply migrations | Server only. A migration can delete everything in a project |
| Issue a password | Server only. The password would have to travel |
| Prune the record of changes, back up, restore, change keys or engine settings | Server only |
| Run SQL | Never |

## Who may use it

Every rule must pass, each time. Anything else is refused.

1. **A person whom the founder named.** The server's own list holds the person's permanent Identity ID. Being an Identity administrator is not enough. Service accounts and forwarded calls are refused.
2. **Through one named application**, with the right scope.
3. **With a token meant for this API only.** It has its own service name, `databaseadmin-api`, apart from the data API. A token that the data API receives is useless here, and the other way round.
4. **Checked online with Identity on every request.** A sign-out, a revoked token or a disabled account counts at once.
5. **Signed in within the last five minutes, for a change.** Renewing a token quietly does not count.

## Requests

Send `Authorization: Bearer TOKEN` with an Identity access token for `databaseadmin-api`.

| Request | Permission | Result |
| --- | --- | --- |
| `GET /v1/projects` | `databaseadmin.projects.read` | Every project and its state |
| `GET /v1/projects/PROJECT` | `databaseadmin.projects.read` | One project, its differences from the plan, and its migrations |
| `POST /v1/plans` | `databaseadmin.projects.write` | What a change would do. Body: `action`, `project`, and `role` to turn off a login |
| `GET /v1/plans/ID` | `databaseadmin.projects.read` | One of your own plans and its result |
| `POST /v1/plans/ID/confirm` | `databaseadmin.projects.write` and a new sign-in | Makes the change. No body |

`action` is `create_project`, `disable_login` or `remove_project`. `role` is `app`, `reader`, `migrate` or `api`.

| Status | Code | Meaning |
| --- | --- | --- |
| 400 | `invalid_body`, `invalid_project`, `invalid_query`, `unknown_action` | The request is malformed, or the action does not exist here |
| 401 | `invalid_token` | No valid token for this API |
| 401 | `insufficient_user_authentication` | Sign the person in again with `prompt=login`, then confirm again |
| 403 | `insufficient_scope`, `forbidden` | The token lacks the permission, or the person is not named |
| 404 | `not_found` | It does not exist, or the plan is not yours |
| 409 | `plan_ended`, `project_changed`, `project_exists`, `project_not_ready`, `name_in_use`, `too_many_projects` | The change cannot be made now |
| 429 | `too_many_requests` | Too many changes or plans in the last hour |
| 503 | `busy`, `temporarily_unavailable` | Another change is running, or Identity or the engine cannot answer |

A finished plan has a `result`: `done`, `refused:not_empty` or `refused:in_use`.

## Making a change

1. The application asks for a plan: `POST /v1/plans` with the action and the project.
2. The answer says exactly what will happen, and has an ID. It changes nothing.
3. The person signs in again and confirms: `POST /v1/plans/ID/confirm`.
4. The server checks everything again, then does it.

A plan belongs to one person, works once, and ends after five minutes. It also ends when anything else happens to the project. Its ID is the operation ID, so a repeated request after a lost connection cannot do the work twice. An interrupted change can be continued with the same confirmation for one hour, and after that only on the server.

This protects against mistakes, repeated requests and old sign-ins. It does **not** protect against a dishonest application, which could send both requests. That is why only one application is accepted, and why the main rule limits the damage.

## The process

- It is a separate program, `gc-database serve-admin`, with its own key for Identity. It has no service unit yet, so nothing starts it. The data API never gets an administration credential.
- It listens only on a private Unix socket. A qualified gateway must come before any network use.
- It uses no cookies and refuses every request that a web page sends.
- It makes one change at a time, at most 10 each hour. It makes at most 60 plans each hour, and stops new projects at 50.
- It needs the `gc_provisioner` password. A flaw that lets someone run code inside this process would therefore reach every project. So it stays small, shares no code path with untrusted SQL, and needs its own operating system account before real data.

## The record

Each plan, change and refused change of a named person is stored in the control catalog: time, person, application, action, project and result. It holds no token, password or network address. If it cannot be stored, the change is refused. At most 300 refusals are kept each hour, so that repeated requests cannot fill the disk. `gc-database prune` removes entries after one year, like the record of changes. The program's log names no person.

Whoever holds the engine's administration password can alter this record. A copy that they cannot reach is a job for Wardveil.

## Turning it off

- It is off unless its file has `"enabled": true`, and it does not start with an empty list of people.
- To stop everything: stop its service. The data API and the applications keep working.
- To stop one person: disable the account in Identity, or remove the person from the list and restart.
- If Identity is down, this API refuses everyone. The commands on the server still work, so an administrator with access to the server is never locked out.

## Threats

| If this happens | What stops it, or limits it |
| --- | --- |
| Someone steals a token | It ends within five minutes, and changes need a recent sign-in. The main rule covers the rest |
| Someone steals an unlocked phone | A change needs a new sign-in: a passkey with a fingerprint, face or PIN |
| The data API is taken over | It has no administration credential, and the tokens it sees name another service |
| The gateway is taken over | It can misuse tokens that pass through it until they end. The main rule limits what they can do |
| The named application is dishonest | The same limits. Each action is recorded |
| An Identity administrator turns bad | They could sign in as a named person. The main rule limits it, and the record shows it |
| A web page sends requests from a signed-in browser | There are no cookies to misuse |
| A flaw in this API runs an attacker's code | Not stopped. See [the process](#the-process) |

## Checked so far

- On December 23, 2026, a disposable Keycloak 26.8.4 showed that a quiet renewal and a second sign-in without the form both keep the old sign-in time. `prompt=login` and `max_age` make the person sign in again, and the new token carries the new time.
- The data API's tests already show that a token for another service, or for two services, is refused.
- Create, turn off and remove-if-empty exist as commands. They are repeatable and tested, including after interruption.
- Tests refuse a person who is not named, a service account, another application, a token for the data API or for both, a revoked token, a missing permission, a web page, and an old or future sign-in time.
- Tests refuse a plan that has ended, belongs to someone else, or no longer fits the project. Six confirmations at once do the work once.
- A test holds a fresh administrator token and tries 13 other actions, six other logins, seven odd project names and unusual requests. The stored rows stay the same, and no answer holds a password, a row or engine text.
- The process is lost at nine points of a confirmed change. The same confirmation finishes it, and the record shows it once.
- 28 of 28 deliberate faults were caught.
- With a disposable Identity engine, a quietly renewed token is refused for a change and a new sign-in is accepted. Turning the person off in Identity stops the next request.
- On December 23, 2026, the same tests passed with GoreeCloud Identity's own build, its approved account rules, and a real browser with a simulated passkey device. An open session on an unlocked phone cannot confirm a change, and neither can an action that was started and given up. A new sign-in with the passkey can.

## Before it is switched on

- Identity and a gateway are running and qualified.
- The process has its own operating system account.
- The tests pass again with the exact Identity version that will run, and with the founder's own devices.
- The founder approves the exact version.

## Start it

Do not do this before the steps above are complete. The file is private, mode 0600:

```json
{
  "environment": "synthetic-development",
  "enabled": false,
  "socket": "/absolute/path/private/admin.sock",
  "engine_file": "/absolute/path/private/engine.json",
  "issuer": "https://identity.example/realms/personal",
  "key_file": "/absolute/path/private/databaseadmin.key",
  "application": "database-admin",
  "administrators": ["PERMANENT-IDENTITY-ID"]
}
```

`gc-database serve-admin --config admin.json` starts it. Make `key_file` as the [data API guide](DATA-API.md#start-the-server) shows, but never share one key between the two services. `max_projects` and `ca_file` are optional.

## Approved rules

The founder approved these on December 23, 2026.

| Rule | Decision |
| --- | --- |
| Who may use it | Only the founder at first. A second person can be named later, so that losing every device does not end remote administration |
| Which actions | The three changes above, and the read-only views. Nothing else |
| Permissions in Identity | `databaseadmin.projects.read` and `databaseadmin.projects.write`, received by `databaseadmin-api` |
| How recent a sign-in must be for a change | Five minutes |
