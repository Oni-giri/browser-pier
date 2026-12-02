---
title: Watches API
description: Set watches on a running browser and wait for page, screen, timer or session events without polling the page yourself.
---

*Since 0.7.* Watches observe a running browser and queue events when a condition becomes true, so your agent waits on one call instead of taking repeated screenshots or snapshots. Watches only read the browser, pause while an agent acts or a person has control, and end when the browser stops.

Every request takes the agent token: `Authorization: Bearer $PIER_TOKEN`. A token sees only its own watches and events; another token's watch answers `404`. Each token may hold up to 4 watches per browser (8 across all tokens on one browser).

## Set a watch

`POST /api/sessions/{id}/watches`

Creates a watch on a running session. It fires when its condition becomes true, and fires again only after the condition has been false and cooldown has passed.

### Request

| Field | Type | Required | Description |
|---|---|---|---|
| `kind` | string | yes | `text`, `changed`, `still`, `url_change`, `title_change`, `tabs`, `timer` or `session`. |
| `text` | string | with `text` | Case-insensitive text to look for, up to 200 characters. Never a password or secret. |
| `gone` | boolean | no | With `text` in API mode only: fire once `text` was seen and later disappears in the same document. |
| `region` | object | no | `{"x", "y", "w", "h"}` in screen pixels for `changed`, `still` and attached screenshots. Defaults to the screen (minus taskbar for screen watches). |
| `percent` | integer | no | With `changed`: percentage of pixels that must change (1 to 99, default 10). |
| `for_s` | integer | with `still` | Seconds the screen or region must stay unchanged. |
| `every_s` | integer | with `timer` | Period in seconds (at least 5 when `screenshot` is `true`). |
| `interval_s` | integer | no | Polling interval in seconds (default 2; `text` in Visual mode defaults to 10, minimum 5). |
| `cooldown_s` | integer | no | Minimum seconds between firings (default 10; `0` for none). |
| `once` | boolean | no | End the watch after its first event. |
| `screenshot` | boolean | no | Attach a PNG of the screen or `region` when it fires (not for `session`). |
| `width` | integer | no | Scale width in pixels for attached screenshots. |
| `keep_alive` | boolean | no | Keep the browser from stopping as idle while you poll events, up to 2 hours since last use. |
| `lifetime_s` | integer | no | Lifetime in seconds; default and maximum `21600` (6 hours). |

### Response

`201 Created`, returning the watch with `id`, `created_at`, `expires_at` and `fired`.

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

### Errors

| Status | `error` | What to do |
|---|---|---|
| 400 | `…` | Fix the field named in the message (for example `gone` in Visual mode or a missing `for_s`). |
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
| `watch` | Sets a watch on a session (uses `every_seconds`, `interval_seconds`, `for_seconds`, `cooldown_seconds`, `lifetime_seconds` and screenshot pixel coordinates for `region`). |
| `wait_for_event` | Long-polls events after `after` (45 seconds by default, up to 4 minutes) and returns attached screenshots inline. |
| `list_watches` | Lists your watches on a session. |
| `renew_watch` | Extends a watch's lifetime from now. |
| `cancel_watch` | Cancels one of your watches. |
