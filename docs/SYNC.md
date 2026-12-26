# Keep the same items on several devices

This is a tested way for an application to keep a person's items, such as notes, the same on every device. It works offline, survives broken connections, and never loses a change silently. It needs only the [data API](DATA-API.md).

**State: development, synthetic data only.** Three simulated devices follow these rules in the [tests](../internal/api/sync_test.go). No application uses it yet. GoreeCloud Memos is planned as the first.

## Set it up

Copy [`0001_synced_items.sql`](../examples/synced-items/0001_synced_items.sql) into the project's migrations and replace `PROJECT` with its name. It makes:

| Table | Purpose |
| --- | --- |
| `item` | One row for each item: `id`, `position`, `deleted`, and `content`, which is any JSON up to 900,000 bytes |
| `sync_state` | One row with the `epoch`. Devices compare it to notice that the server came back from a backup |
| `sync_owner` | The number of each person's last change. No program can read it |

Every change gives the item the owner's next `position`: 1, 2, 3 and so on. Each person has their own numbers.

**Why not a sequence?** Two changes can finish in another order than they began. A device could then see change 8, remember 8, and never ask for change 7. Here a person's next number stays locked until the change before it is saved. Other people do not wait.

## What a device keeps

- Every item as the server had it, with its `position`.
- The highest `position` that it has seen, and the `epoch`.
- Its own waiting changes. **For each one, the `position` of the item that the change was based on.**

The last point matters most. The newest position that the device knows is not good enough. When a device hears of someone else's change, that change is not in the text that is waiting on this device. Comparing with the newest position would overwrite it. The first version of our own test made this mistake and lost a sentence.

## Get what is new

1. `GET /v1/PROJECT/sync_state/1`. If the `epoch` differs from the one the device knows, follow [after a restore](#after-a-restore).
2. `GET /v1/PROJECT/item?order=position&filter=position.gt.LAST&limit=200`
3. Save the rows, and the last `position` with them in one step. Repeat until a page has fewer rows than the limit.

An item that changed twice appears once, in its newest state. If the answer is `answer_too_large`, ask again with half the limit.

## Send what is waiting

| Waiting change | Request |
| --- | --- |
| A new item | `POST` with an `id` that the device made, and `content` |
| A changed item | `GET` the item. If its `position` is the one the change was based on, `PATCH` it with the `ETag` in `If-Match`. Otherwise it is a conflict |
| A deleted item | `PATCH` with `{"deleted": true}` and `If-Match: *` |

**Better, send them all in [one request](DATA-API.md#many-changes-at-once).** Then no item has to be read first, because `expect` names the base:

```json
[
  {"add": {"id": "0198...", "content": {"text": "New"}}},
  {"change": "0199...", "expect": {"position": 41}, "set": {"content": {"text": "Changed"}}},
  {"change": "019a...", "if_match": "*", "set": {"deleted": true}}
]
```

Treat each result like the answer to a single request:

- **`conflict` (409) or `version_changed` (412):** read the item. If it already has this content, an earlier attempt worked and only its answer was lost. Otherwise two devices wrote. Keep the server's version, and save this device's version as a new item, or combine the two if the application can.
- **No answer:** keep the change and repeat it later. Repeating is always safe.
- **`not_found` or `invalid_value` for a deletion:** it is already done.
- **`Retry-After`:** wait that long. See the [limits](DATA-API.md#limits-on-requests).

## Deleting

A deleted item keeps its row, without content. Otherwise a device that was offline would bring it back. Nothing can restore it: not a change, and not a new item with the same ID. Its content stays in the encrypted backups until those expire.

If someone edits an item that another device deleted, the words are saved as a new item.

## After a restore

A restored engine has old numbers, so devices would skip changes. **After every restore, give the project a new epoch before devices connect again.** Do it with a migration that has the next number:

```sql
UPDATE app.sync_state SET epoch = gen_random_uuid();
```

A device that sees a new epoch then:

1. Marks everything it has as waiting: each item as new, and each deleted item as a deletion. Its own unsent changes stay as they are, but count as new.
2. Forgets all positions and reads everything again.
3. Sends what is waiting, as above. What the server still has answers `conflict` and has the same content.

So the devices bring back what the backup did not have. Items that were changed after the backup can appear twice, once for each version. Nothing disappears, and a deleted item stays deleted.

## Limits

- **A first upload takes time.** One person can send [200 changes a second](DATA-API.md#limits-on-requests) in lists: 1,000 items take a few seconds, and 50,000 about four minutes. A request holds at most 1 MiB, so large items need shorter lists.
- **No notice of a change.** A device has to ask.
- **One owner for each item.** Sharing needs other rules.
- **The numbers tell their owner** how many changes there were. Nobody else sees them.
