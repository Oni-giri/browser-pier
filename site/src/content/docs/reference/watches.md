---
title: Watches API
description: Set watches on a running browser and wait for page, screen, sound, file chooser, download, element, timer or session events without polling the page yourself.
---

*Since 0.7.* Watches observe a running browser and queue events when a condition becomes true, so your agent waits on one call instead of taking repeated screenshots or snapshots. Watches only read the browser, pause while an agent acts or a person has control, and end when the browser stops.

Every request takes the agent token: `Authorization: Bearer $PIER_TOKEN`. A token sees only its own watches and events; another token's watch answers `404`. Each token may hold up to 4 watches per browser (8 across all tokens on one browser).

## Set a watch

`POST /api/sessions/{id}/watches`

Creates a watch on a running session. It fires when its condition becomes true, and fires again only after the condition has been false and cooldown has passed.

### Request

| Field | Type | Required | Description |
|---|---|---|---|
| `kind` | string | yes | One of the kinds below. |
| `text` | string | with `text` | Case-insensitive text to look for, up to 200 characters. Never a password or secret. |
| `target` | string | with `element` | The element to look for, up to 500 characters: `role=button[name="Save"]` in either mode; in API mode also `text=Save` and `>> nth=1`, as `act` takes them. |
| `gone` | boolean | no | With `text` in API mode only: fire once `text` was seen and later disappears in the same document. With `element`: fire when no visible element matches. |
| `region` | object | no | `{"x", "y", "w", "h"}` in screen pixels for `changed`, `still` and attached screenshots. Defaults to the screen (minus taskbar for screen watches). |
| `percent` | integer | no | With `changed`: percentage of pixels that must change (1 to 99, default 10). |
| `for_s` | integer | with `still` or `silent` | Seconds the screen or region must stay unchanged, or the browser silent (1 to 3600). |
| `every_s` | integer | with `timer` | Period in seconds (at least 5 when `screenshot` or `snapshot` is `true`). |
| `interval_s` | integer | no | Polling interval in seconds (default 2; `text` in Visual mode and `element` default to 10, minimum 5). |
| `cooldown_s` | integer | no | Minimum seconds between firings (default 10; `0` for none). |
| `once` | boolean | no | End the watch after its first event. |
| `screenshot` | boolean | no | Attach a PNG of the screen or `region` when it fires (not for `session`). |
| `width` | integer | no | Scale width in pixels for attached screenshots. |
| `snapshot` | boolean | no | Attach the page's elements with refs, as `snapshot` (API mode) or `visual_snapshot` (Visual mode) reads them, when it fires (not for `session`). |
| `webhook` | boolean | no | Also ring the admin's webhook (`watch.fired`) when it fires, if the admin turned that on. |
| `keep_alive` | boolean | no | Keep the browser from stopping as idle while you poll events, up to 2 hours since last use. |
| `lifetime_s` | integer | no | Lifetime in seconds; default and maximum `21600` (6 hours). |

### Kinds

| `kind` | Fires when | Default interval |
|---|---|---|
| `text` | `text` appears on the page (or, with `gone`, goes). Already there: fires at once, marked `initial`. | 2 s; 10 s in Visual mode |
| `changed` | More than `percent` of the screen or `region` changes. | 2 s |
| `still` | The screen or `region` stays the same for `for_s`. | 2 s |
| `url_change`, `title_change`, `tabs` | The front tab's address or title changes, or a tab opens or closes. | 2 s |
| `sound` | The browser starts playing sound (a peak above −45 dBFS). Sound already playing when the watch starts looking isn't a start. | 2 s |
| `silent` | The browser plays no sound for `for_s`. Never at once. | 2 s |
| `chooser_opened` | A page's file chooser is open. Already open: fires at once, marked `initial`. Answer it with `POST /api/sessions/{id}/chooser`. | 2 s |
| `download_finished` | A download finishes. The event's `files` names it. | 2 s |
| `element` | An element matching `target` is visible (or, with `gone`, none is). Already there: fires at once, marked `initial`. | 10 s |
| `timer` | Every `every_s`. | |
| `session` | A person takes control or hands back, a handoff opens or ends, or the browser is stopping. | |

`element` in Visual mode reads the accessibility tree, so it takes only `role=` with an optional `[name="…"]`, and refuses `role=generic`. A read of a very large page that is cut short, or in API mode of a page still loading, can say an element is visible, but never that it is gone. Reads of the whole page are made less often when they are slow, up to once a minute.

### Response

`201 Created`, returning the watch with `id`, `created_at`, `expires_at` and `fired`. A watch set with `webhook` also says `webhook_active`: whether the admin turned the webhook on for watches. It doesn't say whether a webhook is set. With `false`, the watch still works over `/events`.

### Example

```sh
curl -s -X POST "https://pier.example.com/api/sessions/$SESSION/watches" \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -d '{"kind": "text", "text": "Build complete", "once": true, "screenshot": true}'
```

```json
{
  "id": "w_4a7f2c9e1b083d6f5e2a19c4",
  "kind": "text",
  "interval_s": 2,
  "text": "Build complete",
  "once": true,
  "cooldown_s": 10,
  "screenshot": true,
  "lifetime_s": 21600,
  "created_at": "2026-12-01T16:30:00Z",
  "expires_at": "2026-12-01T22:30:00Z",
  "fired": 0
}
```

An element watch with a snapshot and the webhook:

```sh
curl -s -X POST "https://pier.example.com/api/sessions/$SESSION/watches" \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -d '{"kind": "element", "target": "role=button[name=\"Pay now\"]", "snapshot": true, "webhook": true}'
```

```json
{
  "id": "w_9c2e5a1f7b3d40e86a1c5f27",
  "kind": "element",
  "interval_s": 10,
  "target": "role=button[name=\"Pay now\"]",
  "cooldown_s": 10,
  "snapshot": true,
  "webhook": true,
  "lifetime_s": 21600,
  "created_at": "2026-12-08T10:00:00Z",
  "expires_at": "2026-12-08T16:00:00Z",
  "fired": 0,
  "webhook_active": false
}
```

### Errors

| Status | `error` | What to do |
|---|---|---|
| 400 | `…` | Fix the field named in the message (for example `gone` with `text` in Visual mode, or a missing `for_s`). |
| 400 | `target: role=generic isn't for Visual mode: …` | Name a role, such as `button` or `link`. |
| 404 | `no such session` | Start the browser first. |
| 409 | `the session isn't running` | Start the browser again. |
| 429 | `too many watches: at most 8 on a browser, and 4 of them yours; cancel one, or wait for one to end` | Cancel a watch or wait for one to end. |

## Wait for events

`GET /api/sessions/{id}/events?after=CURSOR&wait=SECONDS`

Returns queued events after `after` (start with `0`), oldest first, waiting up to `wait` seconds. Every answer returns a `cursor`; pass it as `after` on the next call. If no poll arrives for 2 minutes, watches hibernate until the next poll. An ended session returns `"session_ended": true` and keeps its final event for 5 minutes. After 5 minutes, polling that ended session still returns `200 OK` with `"session_ended": true` and no retained events.

```sh
curl -s "https://pier.example.com/api/sessions/$SESSION/events?after=0&wait=45" \
  -H "Authorization: Bearer $PIER_TOKEN"
```

```json
{
  "events": [
    {
      "cursor": 1796142600001,
      "at": "2026-12-01T16:31:12Z",
      "watch_id": "w_4a7f2c9e1b083d6f5e2a19c4",
      "kind": "text",
      "what": "text \"Build complete\" is on the page",
      "has_screenshot": true,
      "screenshot_bytes": 48210
    }
  ],
  "cursor": 1796142600001
}
```

Events carry BrowserPier's own wording in `what`, never raw page text. Fetch an attached PNG with `GET /api/sessions/{id}/events/{cursor}/screenshot`.

Some events carry more:

| Field | Description |
|---|---|
| `files` | With `download_finished`: the downloads' names, at most 5, then `and N more`. Page text, cleaned to one line each. |
| `snapshot` | With `snapshot`: the page's elements with refs, fenced as `snapshot`'s answer is. The refs work with `act` or `click` until the page navigates or a person has the browser. |
| `snapshot_missing` | Why a snapshot asked for isn't there, for example a person took the browser first. |
| `snapshot_skipped_busy` | `true` when the snapshot was skipped: BrowserPier was reading pages for agents' calls, or this watch had read one moments before. Take one yourself. |
| `screenshot_missing` | Why a screenshot asked for isn't there. |

The webhook's `watch.fired` names the profile, the watch's `id` and the event's `cursor`, never what the watch looks for or anything on the page. It rings once until you read past that event.

| Status | `error` | What to do |
|---|---|---|
| 400 | `after: want a cursor from an earlier answer, or 0` | Pass `0` or the last returned `cursor`. |
| 400 | `after: no such cursor here; use the cursor of your last answer, or 0` | Start from `0` or the cursor from your last response. |
| 400 | `wait: want seconds` | Pass a non-negative integer. |
| 404 | `no such session` | The session does not exist or is outside this token's allowed profiles. |
| 503 | `BrowserPier is shutting down; ask again shortly` | Retry once it's back. |

### Fetch an event screenshot

`GET /api/sessions/{id}/events/{cursor}/screenshot`

Returns the PNG attached to event `cursor` (`image/png`). Once a session ends, any numeric `cursor` returns `410 Gone`.

| Status | `error` | What to do |
|---|---|---|
| 404 | `no such session` | The session does not exist or is outside this token's allowed profiles. |
| 404 | `no screenshot for this event` | Check `has_screenshot` on the event, or check the cursor. |
| 410 | `the screenshot isn't kept any more: it was dropped to make room, its event was read past, or the session ended` | The screenshot aged out or the session ended; take a new screenshot if needed. |

## List, renew and cancel watches

- `GET /api/sessions/{id}/watches` returns `{"watches": […]}` for this token, with `fired`, `last_fired_at`, `expires_at` and `hibernating`.
- `POST /api/sessions/{id}/watches/{wid}/renew` extends `expires_at` from now by `lifetime_s` (or the watch's original lifetime if the body is empty).
- `DELETE /api/sessions/{id}/watches/{wid}` cancels the watch (`204 No Content`). Events already queued remain readable.

## Over MCP

| Tool | Does |
|---|---|
| `watch` | Sets a watch on a session (uses `every_seconds`, `interval_seconds`, `for_seconds`, `cooldown_seconds`, `lifetime_seconds` and screenshot pixel coordinates for `region`; `target`, `snapshot` and `webhook` as above). |
| `wait_for_event` | Long-polls events after `after` (45 seconds by default, up to 4 minutes) and returns attached screenshots and snapshots inline. A Visual-mode snapshot's points are in the screenshot's pixels, as `visual_snapshot` gives them; download names are fenced. |
| `list_watches` | Lists your watches on a session. |
| `renew_watch` | Extends a watch's lifetime from now. |
| `cancel_watch` | Cancels one of your watches. |
