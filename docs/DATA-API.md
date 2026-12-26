# Data API

`gc-database serve` lets an application read and change rows over HTTP. GoreeCloud Identity confirms who is calling, and PostgreSQL decides which rows that person may use.

**State: development.** It answers only on a private Unix socket and only with synthetic data. It has been tested with disposable copies of GoreeCloud Identity: its engine, Keycloak 26.8.4, on every change, and Identity's own build on December 23, 2026, with passkeys and the approved account rules. Since December 25, 2026 it runs beside the running GoreeCloud Identity on one server, with synthetic data and one test program.

## Share a table

Nothing is shared by default. A migration must do three things:

```sql
CREATE TABLE app.note (
  id    uuid PRIMARY KEY DEFAULT uuidv7(),
  owner text NOT NULL DEFAULT current_setting('gc.caller'),
  title text NOT NULL
);
CREATE INDEX ON app.note (owner, id);

-- 1. Turn on row-level security.
ALTER TABLE app.note ENABLE ROW LEVEL SECURITY;

-- 2. Say which rows a caller may use.
CREATE POLICY own_notes ON app.note TO gc_family_notes_api
  USING (owner = current_setting('gc.caller', true));

-- 3. Name the columns and actions to allow.
GRANT SELECT, INSERT (id, title), UPDATE (title), DELETE
  ON app.note TO gc_family_notes_api;
```

The server refuses a table that lacks any of these, or that does not have exactly one primary key column. It never serves views, functions or other schemas.

A policy can use three settings. They last for one request.

| Setting | Value |
| --- | --- |
| `gc.caller` | The Identity issuer, `#`, and the person's or service's permanent ID |
| `gc.client` | The application that sent the request |
| `gc.caller_type` | `person` or `service` |

Do not leave out the index. Without it, PostgreSQL reads everyone's rows to find one person's; see [speed](#speed). The index needs the column that the policy compares, then the key.

Leave `owner` out of the `INSERT` and `UPDATE` grants, as above, so a caller cannot set it.

## Start the server

1. Issue a login: `gc-database issue --engine engine.json --role api --output api-login.json family_notes`
2. Make a directory with mode 0700 for the socket.
3. Make the key that this service signs in to Identity with. The command prints the public half, which goes to Identity. The private half never leaves the file.

   ```sh
   go run github.com/GoreeCloud/identity/integrations/oidc/accesstoken/cmd/client-key new --out identity.key
   ```

4. Write a configuration with mode 0600:

```json
{
  "environment": "synthetic-development",
  "socket": "/absolute/path/private/api.sock",
  "issuer": "https://identity.example/realms/personal",
  "key_file": "/absolute/path/private/identity.key",
  "projects": {
    "family_notes": {
      "credential_file": "/absolute/path/private/api-login.json",
      "clients": { "notes-app": "person" }
    }
  }
}
```

5. Run `gc-database serve --config api.json`

`ca_file` is optional and names a private PEM file for a test issuer. `requests_per_second` is optional in a project; see [limits on requests](#limits-on-requests). The server does not get the engine's administration password. The login expires after 24 hours unless `--ttl` says otherwise. To [renew it](#renew-the-login), no restart is needed.

## Run it as a container

This is the way to run the API beside GoreeCloud Identity on one server. It runs this way on one server since December 25, 2026, with synthetic data. It needs a running Identity service that has this network, from GoreeCloud/identity#41 or later.

The container has no port. Its only network is Identity's private network for services, `goreecloud-identity-services`, which has no internet access. Programs reach the API through the same private socket as before.

1. Make `~/.local/share/goreecloud/database-api/config`, mode 0700. Put `api.json`, the login file and the Identity key there, each with mode 0600.
2. In `api.json`, use the paths inside the container: `/run/api/api.sock` for the socket, and `/config/...` for the other files.
3. Issue the login with an engine file on this server. The container uses the engine's socket directory at the same path.
4. Make the test program's key as `~/.local/share/goreecloud/database-api/check/database-check.key`, the folder with mode 0700 and the file with mode 0600. The container cannot see that folder. Name the program in `api.json`: `"clients": {"database-check": "service"}`.
5. Register both at Identity. Put the public halves in one folder, as `database-api.json` and `database-check.json`, then run `identity.py connect database --keys FOLDER --yes`. Identity restarts, and nobody can sign in for about a minute. See [Identity's guide](https://github.com/GoreeCloud/identity/blob/main/deploy/README.md#an-app-that-only-programs-use).
6. Run `scripts/start-data-api.sh` from a checkout. It builds the program and the image, starts the container, and waits until the API answers. Run it again to replace the container with a newer version.
7. Run `scripts/check-data-api.py`. It signs in as the test program, adds one made-up row, changes it, removes it, and tries what must be refused.

- **After a crash** it starts again by itself. It removes the socket that a killed process left behind, but never one that is in use.
- **Health:** Docker asks the API every 15 seconds without a token and expects a refusal. This shows that the API answers, not that Identity or the engine does.
- **While Identity is down,** the API refuses everyone, and cannot start.
- **The login expires,** so turn on its weekly [renewal](#renew-the-login).
- **To stop it:** `docker stop goreecloud-database-api-api-1`

`scripts/whole-path-test.sh` tests all of this with a disposable installation of Identity.

## Renew the login

```sh
gc-database renew --engine engine.json --role api --ttl 720h --output api-login.json family_notes
```

This gives the login a new password and puts it in the same file. The server reads the file for each new connection, so nothing stops. The old password no longer works.

- **It never turns a login on.** If someone revoked the login, or turned it off through the administration API, the renewal is refused. Use `issue` to turn it on again.
- **After an interruption,** run it again. Until then, the server cannot open new connections.
- **On a schedule:** [`deploy/api/systemd`](../deploy/api/systemd) has a weekly timer for one project, for a login that lasts 30 days. Name the login file after the project, such as `config/family_notes.json`. It is on where the API runs.

## Requests

Send `Authorization: Bearer TOKEN` with an Identity access token for the audience `database-api`. Reading needs the scope `database.rows.read`; changing needs `database.rows.write`. The founder approved both on December 22, 2026. They are listed in Identity's [token rules](https://github.com/GoreeCloud/identity/blob/main/docs/SERVICE-ACCESS-TOKENS.md).

| Request | Result |
| --- | --- |
| `GET /v1/PROJECT/TABLE` | `{"rows": [...]}`, in key order unless `order` says otherwise |
| `GET /v1/PROJECT/TABLE/KEY` | One row |
| `POST /v1/PROJECT/TABLE` | Adds the JSON object in the body; returns the row. A JSON list makes [many changes](#many-changes-at-once) |
| `PATCH /v1/PROJECT/TABLE/KEY` | Changes the named fields; returns the row. Needs `If-Match` |
| `DELETE /v1/PROJECT/TABLE/KEY` | Removes the row; returns nothing. Needs `If-Match` |

A list accepts these parameters:

| Parameter | Meaning |
| --- | --- |
| `select=id,title` | Only these columns |
| `filter=title.eq.Milk` | Compare with `eq`, `ne`, `lt`, `lte`, `gt`, `gte`, or `is.null` and `is.notnull`. Repeat for up to 10; all must match |
| `order=desc` | Reverse key order |
| `order=position` | The order of another column, or `order=position.desc`. The column must be the last one of a unique index and never empty, so that no row is lost between pages. Continue with a `filter`, such as `position.gt.41`, not with `after` |
| `limit=100` | 1 to 200; 50 if absent |
| `after=KEY` | Continue after the last key of the previous page |

### Do not overwrite someone else's change

Every answer that holds one whole row has an `ETag` header: the version of that row. Send it back in `If-Match` when you change or delete the row:

```
PATCH /v1/family_notes/note/0198...  If-Match: "9f2c..."
```

- If the row is still in that version, the change is made and the answer has the new version.
- If anyone changed it first, nothing happens and you get `version_changed`. Read the row again, combine the changes, and retry.
- If two requests arrive together with the same version, exactly one succeeds.
- `If-Match: *` changes the row whatever its version. Use it only when losing another change does not matter.

A list, or an answer with `select`, has no version. Read the single row before you edit it. The version covers the columns that the API may read, so a change in a hidden column does not count.

To keep items the same on several devices, use the tested pattern in [SYNC](SYNC.md).

### Retry safely

To retry a `POST` safely, choose the key yourself. If the first attempt succeeded, the retry returns `conflict` instead of a second row.

### Many changes at once

Send a list of up to 200 changes to `POST /v1/PROJECT/TABLE`:

```json
[
  {"add": {"title": "Milk"}},
  {"change": "0198...", "if_match": "\"9f2c...\"", "set": {"title": "Bread"}},
  {"change": "0199...", "expect": {"position": 41}, "set": {"title": "Eggs"}},
  {"remove": "019a...", "if_match": "*"}
]
```

- **`change` and `remove` name the key** as text, and the version they are based on: `if_match`, as in the header, or `expect`.
- **`expect` holds values that the row must still have.** So nobody has to read the row first only to learn its version. Use a column that gets a new value with every change, such as `position` in the [sync pattern](SYNC.md). A column that can stay the same does not notice someone else's change.

The answer has one result for each change, in the same order. Its status and code are those that the change would get alone:

```json
{"results": [{"status": 201, "version": "\"51aa...\""}, {"status": 412, "code": "version_changed"}, {"status": 200, "version": "\"c07e...\""}, {"status": 204}]}
```

- **Each change is saved for itself.** One refused change does not stop the others or undo them. **So look at every result:** the answer as a whole is 200.
- **If the engine has a problem or 10 seconds are over,** the rest is not tried and gets `temporarily_unavailable`. Send it again.
- **If the list is not understood,** nothing is saved: 400, 413 or 428.
- **If no answer arrives,** some changes may be saved. Repeating the list is safe if every new row has a key that you chose.

## Limits on requests

| For | Limit | Answer beyond it |
| --- | --- | --- |
| One application in one project | 50 each second, and up to 150 at once. Change it with `requests_per_second` | 429 `too_many_requests` |
| One person or service, in all applications together | 20 each second, and up to 60 at once | 503 `temporarily_unavailable` |
| The whole server | 32 open checks with Identity | 503 `temporarily_unavailable` |
| One person or service, in lists of changes in one project | 200 changes each second, and up to 400 at once | 429 `too_many_requests` |
| One application, for lists | 10 changes count as one more request | 429 `too_many_requests` |
| One project | 3 lists at the same time | 429 `too_many_requests` |

These answers have a `Retry-After` header with the seconds to wait. A 503 without it means that Identity or the engine is not working. The second and third limit come from Identity's shared module.

## Errors

An error has only a code: `{"error":{"code":"not_found"}}`. The reason is in the server's log.

| Status | Code | Meaning |
| --- | --- | --- |
| 400 | `invalid_query`, `invalid_body`, `invalid_version` | The request is malformed or names an unknown field |
| 401 | `invalid_token` | No valid token |
| 403 | `insufficient_scope`, `forbidden` | The token or the table's rules do not allow it |
| 404 | `not_found` | It does not exist, or this caller may not know that it does |
| 405, 415 | `method_not_allowed`, `unsupported_media_type` | Wrong method or not JSON |
| 409 | `conflict` | A duplicate key or a broken reference |
| 412 | `version_changed` | Someone else changed the row first |
| 413 | `body_too_large`, `answer_too_large` | Over 1 MiB in, over 200 changes in a list, or over 4 MiB out |
| 422 | `invalid_value` | A value has the wrong type or breaks a rule |
| 428 | `version_required` | A change or delete has no `If-Match` |
| 429 | `too_many_requests` | The application sent too many requests, or a person too many changes |
| 500 | `internal` | A fault in the project's own database code, or a defect |
| 503 | `temporarily_unavailable` | Identity or the engine cannot answer now |

## Speed

`scripts/load-test.sh` measures the API on a disposable engine that keeps its data on disk. The table has 100,000 rows, 500 for each of 200 synthetic people. Results on the development VPS, 2026-12-23, with two CPUs for PostgreSQL:

| Request | At once | Per second | Half within | 95% within |
| --- | --- | --- | --- | --- |
| Read one row | 1 | 564 | 1.6 ms | 2.8 ms |
| Read one row | 8 | 2,376 | 2.9 ms | 6.7 ms |
| Read one row | 24 | 1,946 | 10.7 ms | 25.7 ms |
| List 50 rows | 8 | 1,736 | 4.0 ms | 9.4 ms |
| Add a row | 8 | 1,719 | 4.0 ms | 9.0 ms |
| Change a row | 8 | 1,679 | 4.1 ms | 9.4 ms |

Identity was a fast stand-in here. With a disposable copy of its real engine, reading one row took 9.5 ms for half of the requests, and 17.1 ms for 95%.

**Many changes at once.** One person's first upload of 50,000 small items, with the usual limits, measured on 2026-12-26 on the same server while other work ran:

| Way | Time |
| --- | --- |
| One request for each item | About 42 minutes, calculated from 20 requests a second |
| Lists of 200 | 4 minutes 8 seconds |

Another person who read 50 items about ten times a second meanwhile waited 3.7 ms for half of the answers, 10.1 ms for 95%, and never more than 34 ms.

**The index matters most.** This is a list for a person who has no rows yet:

| Index on the owner | At once | Half within | 95% within |
| --- | --- | --- | --- |
| No | 1 | 36.8 ms | 47.2 ms |
| Yes | 1 | 1.6 ms | 2.6 ms |
| No | 24 | 500.0 ms | 690.4 ms |
| Yes | 24 | 9.3 ms | 22.4 ms |

These numbers have no network in them, and the client ran on the same machine. The [limits on requests](#limits-on-requests) were raised for the test.

## Change record

Each change adds a row to `gc_meta.change` in the same transaction: time, caller, application, action, table and key. It never holds the values. The API can add to this record but cannot read or alter it. The project's owner role can.

`gc-database prune --engine engine.json` removes entries older than one year from every project. `--keep-days` changes that; 30 is the least. A [timer](../deploy/engine/systemd) runs it every day. Removed entries stay in the encrypted backups until those expire, up to about two weeks later.

## Limits

- No network listener. A qualified gateway must come first.
- One table per request. No joins, functions, counts or live updates. A list of changes is not one transaction.
- A duplicate key returns `conflict` even when the other row is hidden. Random keys, such as UUIDs, reveal nothing.
- Every request asks Identity whether the token is still valid, which adds about 8 ms.
- Limits are counted in memory, for each running server. A restart starts them again.
