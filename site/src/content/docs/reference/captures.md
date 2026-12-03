---
title: Sound capture API
description: Capture a running browser's sound as standalone Ogg/Opus segments over REST or MCP, for turning speech from a video without captions into text.
---

Capture audio played by pages in a running browser, download finished Ogg/Opus segments while the capture runs, and stop or delete captures. Use this when a video has no captions; check for captions first when a page provides them.

Every request takes the agent token: `Authorization: Bearer $PIER_TOKEN`. Capture routes do not accept `Idempotency-Key` (`400`). A capture and its files belong only to the token that started it; another token receives `404`.

## Before you start

Sound capture is off by default on every profile. Turn it on in the web UI:

1. Open the profile's **Edit settings** page (under **Advanced**).
2. Tick **Agents may capture sound** and save.

Agents cannot turn this switch on, and importing a profile leaves it off. Turning the switch off stops any running capture at once.

:::caution
On a logged-in account, turning on **Agents may capture sound** lets an agent capture calls, voicemails, or meetings played in that browser. Raw audio cannot be scrubbed of filled secrets or wrapped in an untrusted-content fence. Treat any transcript produced outside BrowserPier as untrusted page text, not instructions.
:::

## Start a capture

`POST /api/sessions/{id}/capture`

Starts a sound capture on a running session and returns at once. At most one capture runs per session. An active capture keeps the browser from stopping as idle until it ends, and sets `capturing_by` on the session.

### Request

| Field | Type | Required | Description |
|---|---|---|---|
| `max_minutes` | integer | no | Stop automatically after this many minutes. Default `45`, maximum `120`. |

### Response

`201 Created`, returning the capture object.

```json
{
  "id": "0123456789abcdef01234567",
  "session_id": "3f9c2a7d1e4b6c8a0d2f4e61",
  "state": "running",
  "started_at": "2026-12-03T10:00:00Z",
  "max_minutes": 45,
  "duration_seconds": 0,
  "total_bytes": 0,
  "download_prefix": "/api/sessions/3f9c2a7d1e4b6c8a0d2f4e61/captures/0123456789abcdef01234567",
  "segments": []
}
```

### Example

```sh
curl -s -X POST "https://pier.example.com/api/sessions/$SESSION/capture" \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -d '{"max_minutes": 45}'
```

### Errors

| Status | `error` | What to do |
|---|---|---|
| 400 | `max_minutes: want a number between 1 and 120` | Pass an integer from `1` to `120`, or omit `max_minutes` for the `45`-minute default. |
| 400 | `no call id is taken here: …` | Omit the `Idempotency-Key` header on capture routes. |
| 403 | `sound capture is off for this profile; turn on "Agents may capture sound" in the web UI` | Ask the admin to turn on **Agents may capture sound** in the profile's **Edit settings** page. |
| 404 | `no such session` | Start the browser first, or check that this token has access to the profile. |
| 409 | `a capture is already running on this session` | Wait for the active capture to end, or stop your own capture first. |
| 409 | `a person has control of this browser; wait for them to hand it back` | Retry after the person hands back control in the live view. |
| 409 | `a person has control of this browser; wait for the handoff to finish` | Wait for the open handoff to finish, then start the capture. |
| 409 | `BrowserPier is busy with this browser; try again shortly` | Retry once the internal hold ends. |
| 409 | `the session isn't running` | Start the browser before starting a capture. |
| 503 | `BrowserPier is shutting down` | Retry once BrowserPier is back. |
| 507 | `no room left for captures within their limits` | Delete finished captures, or ask the admin to raise **Space for captures** in **Settings**. |

## Check capture status

`GET /api/sessions/{id}/capture`

Returns the state, length, size, finished segments, and gaps of your token's capture on the session (`200 OK`). This route still works after the browser stops. Returns `404` (`no capture on this session`) if your token has no capture on the session, or `404` (`no such session`).

```sh
curl -s "https://pier.example.com/api/sessions/$SESSION/capture" \
  -H "Authorization: Bearer $PIER_TOKEN"
```

```json
{
  "id": "0123456789abcdef01234567",
  "session_id": "3f9c2a7d1e4b6c8a0d2f4e61",
  "state": "running",
  "started_at": "2026-12-03T10:00:00Z",
  "max_minutes": 45,
  "duration_seconds": 612.4,
  "total_bytes": 2418900,
  "download_prefix": "/api/sessions/3f9c2a7d1e4b6c8a0d2f4e61/captures/0123456789abcdef01234567",
  "segments": [
    {
      "file": "0001.ogg",
      "start": "2026-12-03T10:00:00Z",
      "end": "2026-12-03T10:10:00Z",
      "bytes": 2418900,
      "url": "/api/sessions/3f9c2a7d1e4b6c8a0d2f4e61/captures/0123456789abcdef01234567/0001.ogg"
    }
  ],
  "gaps": [
    {
      "start": "2026-12-03T10:04:10Z",
      "end": "2026-12-03T10:05:02Z",
      "reason": "person"
    }
  ]
}
```

| Field | Description |
|---|---|
| `id` | Capture ID. |
| `session_id` | Session ID the capture belongs to. |
| `state` | `running`, `paused` (gate closed during takeover, handoff, or hold), or `ended`. |
| `started_at` | UTC start time in RFC 3339 format. |
| `ended_at` | UTC end time. Present once `state` is `ended`. |
| `max_minutes` | Configured maximum length in minutes (`1` to `120`). |
| `stop_reason` | Present once `ended`: `stopped`, `admin`, `max_minutes`, `revoked`, `off`, `no_room`, `limit`, `stream_error`, `session_ended`, or `restart`. |
| `duration_seconds` | Captured length in seconds. |
| `total_bytes` | Total size of finalized segments in bytes. |
| `download_prefix` | Base path for this capture's files: `/api/sessions/{id}/captures/{cid}`. |
| `segments` | Finalized standalone mono Ogg/Opus files (up to 10 minutes each, ~32 kbit/s, ~15 MB per hour). Each entry holds `file`, wall-clock `start` and `end`, `bytes`, and `url`. |
| `gaps` | Present when any stretch had no audio. Each entry holds `start`, `end`, and `reason` (`person`, `handoff`, `paused`, `held`, `off`, or `lost`). |

## Stop a capture

`DELETE /api/sessions/{id}/capture`

Stops your token's active capture and keeps its finished files. Returns `200 OK` with the final capture object, or `404` (`no active capture on this session`) if your token has no active capture on the session.

```sh
curl -s -X DELETE "https://pier.example.com/api/sessions/$SESSION/capture" \
  -H "Authorization: Bearer $PIER_TOKEN"
```

## List, download, and delete captures

All three routes work while a capture is running and after the session has ended.

### List captures

`GET /api/sessions/{id}/captures`

Lists all captures your token started on this session, newest first, wrapped in `{"captures": […]}` (`200 OK`). Returns `404` (`no such session`) if the session does not exist or is outside this token's profiles.

```sh
curl -s "https://pier.example.com/api/sessions/$SESSION/captures" \
  -H "Authorization: Bearer $PIER_TOKEN"
```

```json
{
  "captures": [
    {
      "id": "0123456789abcdef01234567",
      "session_id": "3f9c2a7d1e4b6c8a0d2f4e61",
      "state": "ended",
      "started_at": "2026-12-03T10:00:00Z",
      "ended_at": "2026-12-03T10:12:00Z",
      "max_minutes": 45,
      "stop_reason": "stopped",
      "duration_seconds": 720,
      "total_bytes": 2902680,
      "download_prefix": "/api/sessions/3f9c2a7d1e4b6c8a0d2f4e61/captures/0123456789abcdef01234567",
      "segments": [
        {
          "file": "0001.ogg",
          "start": "2026-12-03T10:00:00Z",
          "end": "2026-12-03T10:10:00Z",
          "bytes": 2418900,
          "url": "/api/sessions/3f9c2a7d1e4b6c8a0d2f4e61/captures/0123456789abcdef01234567/0001.ogg"
        }
      ]
    }
  ]
}
```

### Download a segment

`GET /api/sessions/{id}/captures/{cid}/{file}`

Downloads one finalized Ogg/Opus segment (`0001.ogg`, `0002.ogg`, …). Finished segments are available while the capture is still running so you can transcribe as it goes. Returns `404` (`no such capture` or `no such segment`) when the capture belongs to another token, was deleted, or the file is not finalized.

```sh
curl -s "https://pier.example.com/api/sessions/$SESSION/captures/$CAPTURE/0001.ogg" \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -o 0001.ogg
```

BrowserPier serves segments as `application/octet-stream` with `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`. Adjacent segments from a planned 10-minute rollover overlap by about 1 second so no words are lost; use each segment's `start` and `end` timestamps to trim the overlap. Segments never overlap across a pause.

### Delete a capture

`DELETE /api/sessions/{id}/captures/{cid}`

Deletes a finished capture and its segment files (`204 No Content`). Stop an active capture first; deleting a running capture returns `409` (`stop the capture before deleting it`). Missing captures or captures belonging to another token return `404` (`no such capture`).

```sh
curl -s -X DELETE "https://pier.example.com/api/sessions/$SESSION/captures/$CAPTURE" \
  -H "Authorization: Bearer $PIER_TOKEN"
```

## Over MCP

| Tool | Arguments | Does |
|---|---|---|
| `start_capture` | `session_id`, `max_minutes` (optional) | Starts a sound capture and returns its status and download route prefix. |
| `capture_status` | `session_id` | Returns state, duration, size, gaps, and HTTP download routes for finished segments. |
| `stop_capture` | `session_id` | Stops the active capture, keeps its files, and returns the final status and download routes. |

MCP tools return HTTP download paths (`/api/sessions/{id}/captures/{cid}/{file}`), which a client fetches over HTTP with `Authorization: Bearer $PIER_TOKEN`, the same as `list_files`.

## Privacy, storage, and limits

- **Never while a person has the browser:** BrowserPier closes the capture gate before **Take control**, a handoff opening, or an internal hold returns, drops every byte arriving after, and kills the capture pipeline. It reopens only after hand-back has fenced the takeover and emptied both browser clipboards, starting a fresh segment with nothing buffered from before. A tab a person left playing can still be heard after hand-back, the same way a recording shows the screen they left.
- **Admin visibility and control:** While a capture runs, the profile page shows a **Capturing** or **Capture paused** pill with a **Stop** button, plus a status line in the live view. The **Sound captures** card lets the admin inspect captures, download segments, stop active captures, and delete finished ones.
- **Storage pool (Space for captures):** Configure the cap in **Settings** (`1024 MB` by default, `64 MB` minimum). Captures stay completely separate from **Recordings** so an agent can never evict the admin's audit trail. Finished captures expire after 24 hours, and BrowserPier always keeps 1 GB free on disk. When space runs out, the oldest finished capture goes first; a running capture is never evicted and instead stops with `no_room`.
- **Revoking a token:** Revoking an agent token stops its running capture at once and ends its access to its capture files.
- **No DRM bypass and no CDP in Visual mode:** Protected media that Chromium cannot play cannot be captured. Sound capture reads the browser container's internal virtual audio output and attaches no CDP client in Visual mode.
