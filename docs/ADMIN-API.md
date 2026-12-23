# Administration API design

**State: a design. Nothing here is built.** It waits for the founder's [decisions](#decisions-for-the-founder).

It would let an administrator manage projects by signing in, instead of running commands on the server.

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

## Making a change

1. The application asks for a plan: `POST /v1/plans` with the action and the project.
2. The answer says exactly what will happen, and has an ID. It changes nothing.
3. The person signs in again and confirms: `POST /v1/plans/ID/confirm`.
4. The server checks everything again, then does it.

A plan belongs to one person, works once, and ends after five minutes. Its ID is also the operation ID, so a repeated request after a lost connection cannot do the work twice.

This protects against mistakes, repeated requests and old sign-ins. It does **not** protect against a dishonest application, which could send both requests. That is why only one application is accepted, and why the main rule limits the damage.

## The process

- It is a separate program, `gc-database serve-admin`, with its own service unit and its own key for Identity. The data API never gets an administration credential.
- It listens only on a private Unix socket. A qualified gateway must come before any network use.
- It uses no cookies and refuses requests from web pages on other sites.
- It makes one change at a time, at most 10 each hour, and keeps at most 50 projects.
- It needs the `gc_provisioner` password. A flaw that lets someone run code inside this process would therefore reach every project. So it stays small, shares no code path with untrusted SQL, and needs its own operating system account before real data.

## The record

Each plan, confirmation and refusal of a known person is stored in the control catalog: time, person, application, action, project and result. It holds no token, password or network address. It is kept for one year, like the record of changes.

Whoever holds the engine's administration password can alter this record. A copy that they cannot reach is a job for Wardveil.

## Turning it off

- It is off unless the configuration turns it on, and it does not start with an empty list of people.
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

**Gap:** Identity's shared module does not give services the time of sign-in. It reads the value already. Adding it there comes first, so that this project does not parse tokens itself.

## Before it is switched on

- Tests refuse a person who is not on the list, a service account, another application, a token for the data API, and a sign-in that is six minutes old.
- Tests refuse a plan that is old, used, changed, or confirmed by someone else, and a plan whose project has changed since.
- Tests show that no request returns a password or a row, and that server-only actions do not exist as requests.
- Deliberate faults in each check are caught.
- A stolen-token exercise shows the worst case to be what this page says.
- Identity and a gateway are running and qualified.
- The founder approves the exact version.

## Decisions for the founder

| Decision | Recommendation |
| --- | --- |
| Who may use it | Only the founder at first. A second person later, so that losing every device does not end remote administration |
| Which actions | The three changes above, and the read-only views |
| New permissions in Identity | `databaseadmin.projects.read` and `databaseadmin.projects.write`, received by `databaseadmin-api` |
| How recent a sign-in must be for a change | Five minutes |
