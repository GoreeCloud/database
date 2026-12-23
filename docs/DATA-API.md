# Data API

`gc-database serve` lets an application read and change rows over HTTP. GoreeCloud Identity confirms who is calling, and PostgreSQL decides which rows that person may use.

**State: development.** It answers only on a private Unix socket and only with synthetic data. It has been tested with a disposable Keycloak 26.8.4, the engine that GoreeCloud Identity is built on, but not with the running Identity service. No client is registered with that service.

## Share a table

Nothing is shared by default. A migration must do three things:

```sql
CREATE TABLE app.note (
  id    uuid PRIMARY KEY DEFAULT uuidv7(),
  owner text NOT NULL DEFAULT current_setting('gc.caller'),
  title text NOT NULL
);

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

`ca_file` is optional and names a private PEM file for a test issuer. `requests_per_second` is optional in a project; see [limits on requests](#limits-on-requests). The server does not get the engine's administration password. When the login expires, issue a new one and restart.

## Requests

Send `Authorization: Bearer TOKEN` with an Identity access token for the audience `database-api`. Reading needs the scope `database.rows.read`; changing needs `database.rows.write`. The founder approved both on December 22, 2026. They are listed in Identity's [token rules](https://github.com/GoreeCloud/identity/blob/main/docs/SERVICE-ACCESS-TOKENS.md).

| Request | Result |
| --- | --- |
| `GET /v1/PROJECT/TABLE` | `{"rows": [...]}`, in key order |
| `GET /v1/PROJECT/TABLE/KEY` | One row |
| `POST /v1/PROJECT/TABLE` | Adds the JSON object in the body; returns the row |
| `PATCH /v1/PROJECT/TABLE/KEY` | Changes the named fields; returns the row. Needs `If-Match` |
| `DELETE /v1/PROJECT/TABLE/KEY` | Removes the row; returns nothing. Needs `If-Match` |

A list accepts these parameters:

| Parameter | Meaning |
| --- | --- |
| `select=id,title` | Only these columns |
| `filter=title.eq.Milk` | Compare with `eq`, `ne`, `lt`, `lte`, `gt`, `gte`, or `is.null` and `is.notnull`. Repeat for up to 10; all must match |
| `order=desc` | Reverse key order |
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

### Retry safely

To retry a `POST` safely, choose the key yourself. If the first attempt succeeded, the retry returns `conflict` instead of a second row.

## Limits on requests

| For | Limit | Answer beyond it |
| --- | --- | --- |
| One application in one project | 50 each second, and up to 150 at once. Change it with `requests_per_second` | 429 `too_many_requests` |
| One person or service, in all applications together | 20 each second, and up to 60 at once | 503 `temporarily_unavailable` |
| The whole server | 32 open checks with Identity | 503 `temporarily_unavailable` |

These answers have a `Retry-After` header with the seconds to wait. A 503 without it means that Identity or the engine is not working. The last two limits come from Identity's shared module.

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
| 413 | `body_too_large`, `answer_too_large` | Over 1 MiB in, or over 4 MiB out |
| 422 | `invalid_value` | A value has the wrong type or breaks a rule |
| 428 | `version_required` | A change or delete has no `If-Match` |
| 429 | `too_many_requests` | The application sent too many requests |
| 500 | `internal` | A fault in the project's own database code, or a defect |
| 503 | `temporarily_unavailable` | Identity or the engine cannot answer now |

## Change record

Each change adds a row to `gc_meta.change` in the same transaction: time, caller, application, action, table and key. It never holds the values. The API can add to this record but cannot read or alter it. The project's owner role can.

`gc-database prune --engine engine.json` removes entries older than one year from every project. `--keep-days` changes that; 30 is the least. A [timer](../deploy/engine/systemd) runs it every day. Removed entries stay in the encrypted backups until those expire, up to about two weeks later.

## Limits

- No network listener. A qualified gateway must come first.
- One table per request. No joins, functions, counts, bulk changes or live updates.
- A duplicate key returns `conflict` even when the other row is hidden. Random keys, such as UUIDs, reveal nothing.
- Every request asks Identity whether the token is still valid. Speed under load has not been measured.
- Limits are counted in memory, for each running server. A restart starts them again.
