# Engine protocol (v1)

The Mac app launches the engine binary as a child process and talks to it
over the engine's **stdin/stdout**, one JSON object per line. Nothing listens
on a network port, so no other app or website can reach the engine.

- **stdout** carries protocol messages only.
- **stderr** carries JSON log lines. The app appends them to its log file.
- When stdin closes (the app quit or crashed), the engine disconnects and exits.

```
engine --data-dir ~/Library/Application\ Support/<App> \
       --cache-dir ~/Library/Caches/<App>
```

`--dev-session-file <path>` makes the engine load and save the pairing session
in a file itself. It exists only for development without the app; in the
shipping app, the app keeps the session in the Keychain (see `session.changed`).

## Framing

App → engine, a request:

```json
{"id": 7, "method": "messages.list", "params": {"conversation_id": "123"}}
```

Engine → app, its response (exactly one per request, in any order):

```json
{"id": 7, "result": {"messages": []}}
{"id": 7, "error": {"code": "not_connected", "message": "Your phone isn't connected"}}
```

Engine → app, events (no `id`, sent at any time):

```json
{"event": "message.upsert", "data": {"message": {}}}
```

Times are **milliseconds since the Unix epoch** (`Int64`). Field names are
`snake_case`. Optional fields are omitted when empty.

## Lifecycle

1. The app launches the engine and calls `start` with the session blob from
   the Keychain, or no session if there isn't one.
2. If there's no session, the status is `unpaired`. The app shows onboarding:
   it signs in to Google in a web view, then calls `pair.begin` with the
   cookies. It shows the returned emoji and waits for `pair.finished` or
   `pair.failed`.
3. Whenever the session changes (pairing, token refresh, rotated cookies), the
   engine emits `session.changed`. The app writes the blob to the Keychain,
   or deletes it when `session` is `null`.
4. When a pairing stops working (`needs_repair`), the engine keeps whichever
   half still works in the session blob, as mautrix-gmessages does. If the
   phone ended the pairing, it keeps the Google sign-in (`saved_sign_in:
   true`), so `pair.begin` with no cookies needs only the emoji tap. If Google
   signed the Mac out, it keeps the pairing, so `pair.begin` with a fresh
   sign-in of the same account resumes it with nothing to do on the phone
   (the emoji comes back empty and `pair.finished` follows). `unpair` forgets
   both.
5. The app reads `conversations.list` and `messages.list` from the local
   database, and listens for `*.upsert` events to stay current.

## Status

`status` event / `status.get` result:

```json
{"state": "connected", "phone_responding": true, "battery_low": false, "detail": "", "saved_sign_in": false}
```

| state          | meaning | what the app shows |
|----------------|---------|--------------------|
| `starting`     | engine launched, `start` not called yet | nothing |
| `unpaired`     | no session | onboarding |
| `pairing`      | `pair.begin` in progress | emoji screen |
| `connecting`   | connecting or reconnecting | subtle "Connecting…" |
| `connected`    | live | nothing |
| `inactive`     | Messages for web was opened elsewhere and took over | banner with "Use Here" → `session.take_over` |
| `needs_repair` | Google or the phone revoked the pairing | "Pair again" → onboarding (straight to the emoji if `saved_sign_in`) |
| `error`        | the app's own state when the engine process stopped | banner with Try Again → relaunch |

The engine retries on its own: failed connects back off from 2 seconds to a
minute and keep going, and a connection libgm gives up on starts over the
same way unless the error means the pairing ended. The app also calls
`reconnect` when the Mac wakes or its network changes.

`phone_responding: false` while connected means the phone is offline. Sends
still queue; the app should say "Messages will send when your phone
reconnects".

## Methods

| method | params | result |
|---|---|---|
| `start` | `session?: string` | `status` |
| `status.get` | — | `status` |
| `pair.begin` | `cookies?: {name: value}` (none: reuse the saved sign-in) | `{emoji, emoji_svg_url}`; `emoji` is empty when a signed-out pairing resumed |
| `pair.cancel` | — | `{}` |
| `unpair` | — | `{}` (also emits `session.changed` with `null`) |
| `session.take_over` | — | `{}` |
| `reconnect` | `reason?` | `status`; starts a fresh connection unless there's no pairing, another browser has the session, or one began in the last 3 seconds |
| `conversations.list` | `limit? (100)`, `folder? ("" inbox, "spam", "deleted")` | `{conversations: [Conversation]}`, newest first. `spam` first asks Google for its Spam & blocked folder; `deleted` is the phone's trash, as far as Ferry has seen it |
| `conversations.get` | `conversation_id` | `{conversation}` |
| `conversations.mark_read` | `conversation_id` | `{}` |
| `messages.list` | `conversation_id, limit? (50), before_ts?` | `{messages: [Message], has_more}`, oldest first |
| `messages.load_older` | `conversation_id, count? (50)` | `{added, has_more}`, fetched from the phone |
| `messages.send` | `conversation_id, text?, attachments?: [{path, mime?, name?}], reply_to_id?` | `{tmp_ids: [string]}` |
| `messages.retry` | `message_id` (a failed message's `id`) | `{tmp_ids: [string]}` |
| `messages.react` | `message_id, emoji, action: "add"\|"remove"\|"switch"` | `{}` |
| `messages.search` | `query, limit? (50)` | `{messages: [Message]}`, newest first |
| `media.get` | `message_id, index` | `{path, mime, is_thumbnail}` |
| `avatars.get` | `participant_ids` | `{avatars: {participant_id: path}}`; participants without a photo are left out |
| `contacts.list` | — | `{contacts: [{id, participant_id, name, number, formatted_number}]}` |
| `conversations.start` | `numbers, name?` | `{conversation}`, found or created; several numbers make a group |
| `typing.set` | `conversation_id` | `{}` |
| `shutdown` | — | `{}`, then the engine exits |

`messages.send` writes the message to the database immediately with status
`sending` and emits `message.upsert`, so the bubble appears instantly. Its `id`
is its `tmp_id` until the phone confirms it. Then a `message.upsert` arrives
with the real `id` and the same `tmp_id`, and **the app replaces the bubble whose
`id` equals that `tmp_id`**. If the send fails, the status becomes `failed` and
`failure_reason` says why. Each attachment is sent as its own message, followed
by the text, as in Messages. Attachments should be JPEG, PNG, GIF, MP4 or
similar; the app converts HEIC photos to JPEG before sending.

`messages.list` reads only the local database. `has_more: false` means there's
nothing older stored locally, so the app calls `messages.load_older` to fetch the
next page from the phone, and stops when that returns `has_more: false`. The
first `messages.list` for a conversation that was never synced fetches its
recent messages from the phone before answering.

A `conversation.upsert` with `archived: true` means the conversation should be
removed from the list (archived, deleted, spam or blocked on the phone). Its
`folder` says where it went, if anywhere the app lists: `spam` (spam or
blocked) or `deleted` (the phone's trash).

### Error codes

`bad_params`, `not_connected`, `not_paired`, `not_found`, `phone_rejected`,
`phone_offline`, `pairing_failed`, `internal`.

## Events

| event | data |
|---|---|
| `status` | status object |
| `session.changed` | `{session: string \| null}` |
| `pair.finished` | `{}` |
| `pair.failed` | `{code, message}`, where code is one of `wrong_emoji`, `cancelled`, `timeout`, `no_phone`, `no_account_pairing`, `phone_inactive`, `phone_not_responding`, `rejected`, `offline`, `unknown` |
| `conversation.upsert` | `{conversation}` |
| `message.upsert` | `{message}` |
| `message.delete` | `{conversation_id, message_id}` |
| `typing` | `{conversation_id, participant_id, typing}` |
| `sync` | `{phase: "conversations"\|"messages"\|"done", done, total}` |

## Types

### Conversation

```json
{
  "id": "123",
  "name": "Sam Lee",
  "is_group": false,
  "is_rcs": true,
  "unread": true,
  "pinned": false,
  "read_only": false,
  "last_ts": 1762550000000,
  "avatar_color": "#4285F4",
  "preview": {"text": "See you at 6", "from_me": false, "sender_name": "Sam"},
  "participants": [
    {"id": "5", "name": "Sam Lee", "first_name": "Sam", "number": "+15551234567",
     "formatted_number": "(555) 123-4567", "is_me": false, "avatar_color": "#4285F4",
     "contact_id": "42"}
  ]
}
```

### Message

```json
{
  "id": "4567",
  "tmp_id": "tmp_123",
  "conversation_id": "123",
  "sender_id": "5",
  "from_me": false,
  "ts": 1762550000000,
  "kind": "message",
  "text": "See you at 6",
  "subject": "",
  "status": "received",
  "failure_reason": "",
  "is_rcs": true,
  "reply_to_id": "",
  "attachments": [
    {"index": 0, "name": "IMG_1.jpg", "mime": "image/jpeg", "size": 123456,
     "width": 1200, "height": 900, "available": true}
  ],
  "reactions": [{"emoji": "❤️", "participant_ids": ["5"], "from_me": false}]
}
```

`kind` is `message` or `system`. System messages are things like
"Sam left the group", and the app shows them as centered gray text.

`status` is one of:

| status | meaning |
|---|---|
| `sending` | not yet handed to the network |
| `sent` | sent |
| `delivered` | delivered to the recipient |
| `read` | read by the recipient (RCS only) |
| `failed` | not delivered; see `failure_reason`; retry with `messages.retry` |
| `received` | incoming |
| `downloading` | incoming, the phone is still downloading it (MMS) |
| `download_failed` | incoming MMS the phone couldn't download |
