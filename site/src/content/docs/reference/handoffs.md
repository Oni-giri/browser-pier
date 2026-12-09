---
title: Handoffs API
description: Ask a person to take over a running browser, wait for them to hand back, or withdraw the request. Fields, statuses and errors.
---

A handoff asks a person to take over a running browser for a step the agent can't do. It gives a one-time link that lasts 15 minutes. For the whole flow, with examples, see [Hand a browser to a person](/docs/guides/handoff/).

Every request takes the agent token: `Authorization: Bearer $PIER_TOKEN`.

## Ask for a handoff

`POST /api/sessions/{id}/handoff`

Opens a handoff on a running session and returns its link. The agent is paused until the handoff ends: screenshots still work, but input and page actions answer `409` and CDP connections close.

### Request

| Field | Type | Required | Description |
|---|---|---|---|
| `reason` | string | yes | `sensitive_input`, `captcha`, `file_upload`, `review` or `manual_step`. |
| `detail` | string | no | What the person should do, such as "Enter the 2FA code". Up to 500 characters; longer is cut. |
| `require` | string | no | `link`, `pin` or `signin`. Raises the profile's policy for this handoff; a lower level is ignored. |
| `until_url` | string | no | Ends the handoff as `done` when the tab in front reaches an address containing this text. 4 to 200 characters, matched against the origin and path, without `?` or `#`. It must name a page: a path with at least 2 characters besides `/` and `.`, such as `/account` or `/ok/` (`/ok` is under 4 characters), or a host, such as `example.com/home`, `app.example.com`, `localhost` or `[::1]:8080`. Patterns like `.com`, `www.` or `https:///account` answer `400`. |

### Response

`201 Created`, with a [handoff](#the-handoff-object) that also has `url` and `expires_in`.

### Example

```sh
curl -s -X POST "https://pier.example.com/api/sessions/$SESSION/handoff" \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -d '{"reason": "captcha", "detail": "Solve the CAPTCHA on the sign-in page"}'
```

```json
{
  "id": "h_mfrgg2lbnfxgk4tf",
  "session_id": "3f9c2a7d1e4b6c8a0d2f4e61",
  "profile": "github",
  "status": "pending",
  "reason": "captcha",
  "policy": "pin",
  "origin": "https://github.com",
  "url": "https://pier.example.com/h/…",
  "expires_at": "2026-11-17T16:45:00Z",
  "expires_in": 900,
  "message": "Send the URL to the person through your own channel, then wait on GET /api/handoffs/{id}?wait=900. You are paused until they hand back."
}
```

### Errors

| Status | `error` | What to do |
|---|---|---|
| 404 | `no such session` | Start the session first. |
| 409 | `no handoff PIN is set: ask the person to set one in Settings, or use require=signin` | Ask the person to set a PIN, or use `"require": "signin"`. |
| 409 | `a handoff is already open for this browser: …` | Wait on the open one, or withdraw it. The message gives its ID. |
| 409 | `the session isn't running` | Start the session again. |
| 409 | `a person has this browser; wait until they hand it back` | A person already holds control; wait for them to hand back. |
| 400 | `reason: want sensitive_input, captcha, file_upload, review or manual_step` | Use one of these. |
| 400 | `require: want link, pin or signin` | Use one of these, or leave `require` out. |
| 400 | `until_url: …` | The rest of the message says what's wrong with the pattern. |

## Ask for a login from the vault

`POST /api/sessions/{id}/credential`

Asks for one field of the profile's vault login to be filled into the field that has the focus. A person approves the fill on a one-time link, or has already chosen **Always** for this page; you never see the value. It works only if the admin ticked **May request logins from the vault** on your token. `GET /api/profiles` then shows each profile's `login`: its label and which fields are set.

Click into the field first. BrowserPier checks the page before it asks anyone: one tab in front (in Visual mode, the one with the keyboard), on a site the login is for, the focused field of the kind you asked for, in the page itself (not a frame), and its form posting to a site the login is for.

### Login request

| Field | Type | Required | Description |
|---|---|---|---|
| `field` | string | yes | `username`, `password` or `totp` (the 2FA code). |
| `require` | string | no | `pin` or `signin`. The link always asks for at least the PIN, or the admin's sign-in when no PIN is set; a lower level is ignored. |

### Login response

`202 Accepted` with `{"handoff": {…}, "prompt": "Fill the password for https://accounts.example.com"}`. The handoff is a [handoff object](#the-handoff-object) with `reason` `credential` and `field`. Send its `url` to the person, then [wait for it](#wait-for-the-hand-back) as for any handoff. The person answers **No**, **Allow once**, **Always** or **I'll do it myself**; the statuses below say which.

`200 OK` when the person chose **Always** for this request before: BrowserPier fills the field at once, and no handoff opens. Send `require` as `pin` or `signin` to have a person asked all the same; `link` raises nothing, so a standing approval still answers.

```json
{"status": "filled", "standing": true, "field": "password", "origin": "https://accounts.example.com", "message": "BrowserPier filled the password for https://accounts.example.com at once: …"}
```

| Field | Description |
|---|---|
| `status` | `filled`, or `fill_failed` when the fill didn't work. |
| `standing` | Always `true`: a standing approval answered, not a person. |
| `field`, `origin` | What was filled, and the site. |
| `note` | With `fill_failed`: why. Re-read the page before acting. |

**Always** covers one token, one profile, one vault login, one field, one mode and one page: the same origin and path. The query doesn't count, so `/login?next=/home` is the same page as `/login`; `/settings/security` is another and asks again. It is never offered on a profile whose handoff policy is **Full sign-in**, or for a login that asks for the master password again. It ends after 90 days unused, when the admin revokes it, and when your token loses **May request logins from the vault** or is revoked.

### Login example

```sh
curl -X POST https://pier.example.com/api/sessions/$ID/credential \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -d '{"field": "password"}'
```

### Login errors

| Status | `error` | What to do |
|---|---|---|
| 404 | `no such session` | Start the session first. |
| 403 | `this agent may not request logins; the admin can allow it in Agents` | Ask the admin, or ask for a [handoff](#ask-for-a-handoff) instead. |
| 429 | `too many fill requests for this profile: at most 10 in 10 minutes` | Wait. Refused requests count too. |
| 409 | `restart the browser to use this login: …` | Stop the session and start it again. |
| 409 | `no page has the keyboard: …`, `the field with the focus doesn't look like a password field: …` | Click into the field, then ask again. |
| 409 | `the profile's login isn't for https://…`, `the field's form posts to https://…, which the profile's login isn't for` | The page isn't the login's site. Don't ask again here. |
| 409 | `the browser is busy: try again in a moment` | Another fill has the browser. Ask again in a few seconds. |
| 409 | `fills are stopped in this browser: …` | Ask for a handoff: a person must have the browser before fills go on. |
| 409 | `the profile has no login from the vault…`, `the profile's login has no 2FA code` | The admin links one, or sets the field, in the vault. |
| 503 | `the vault couldn't be reached: …` | Try later. The admin sees why in Settings → Vault. |
| 400 | `field: want username, password or totp` | Use one of these. |

## Wait for the hand-back

`GET /api/handoffs/{id}?wait=SECONDS`

Returns the [handoff](#the-handoff-object). With `wait`, it holds the request open until the status changes or `wait` seconds pass, whichever is first. `wait` is capped at 900. Without it, it answers at once.

```sh
curl -s "https://pier.example.com/api/handoffs/$HANDOFF?wait=900" \
  -H "Authorization: Bearer $PIER_TOKEN"
```

```json
{
  "id": "h_mfrgg2lbnfxgk4tf",
  "session_id": "3f9c2a7d1e4b6c8a0d2f4e61",
  "profile": "github",
  "status": "done",
  "reason": "captcha",
  "policy": "pin",
  "origin": "https://github.com",
  "expires_at": "2026-11-17T16:45:00Z",
  "note": "solved it",
  "message": "The person handed back. The page may have changed: re-read it before acting."
}
```

While `status` is `pending`, call it again.

| Status | `error` | What to do |
|---|---|---|
| 404 | `no such handoff` | Check the ID. A token sees only handoffs on its profiles. |
| 400 | `wait: want seconds` | Give a whole number of seconds, 0 or more. |
| 503 | `the browser is still being handed back; ask again shortly` | Wait a moment and call it again. |
| 503 | `BrowserPier is shutting down` | Retry once it's back. |

## Withdraw a handoff

`DELETE /api/handoffs/{id}`

Takes back a request the agent no longer needs. The link stops working, the status becomes `cancelled` and the agent has the browser back. The body is optional.

| Field | Type | Required | Description |
|---|---|---|---|
| `note` | string | no | Why, for the activity log. |

```sh
curl -s -X DELETE "https://pier.example.com/api/handoffs/$HANDOFF" \
  -H "Authorization: Bearer $PIER_TOKEN" \
  -d '{"note": "found another way"}'
```

Returns the [handoff](#the-handoff-object), with `note` `the agent withdrew it: found another way`.

| Status | `error` | What to do |
|---|---|---|
| 404 | `no such handoff` | Check the ID. |
| 409 | `a person has opened this link; wait for them to hand back` | Too late to withdraw: wait instead. |
| 400 | `want {"note": "..."} or nothing` | Send only `note`, or no body. |
| 503 | `the browser is still being handed back; ask again shortly` | Wait a moment and check the handoff status. |
| 503 | `BrowserPier is shutting down` | Retry once it's back. |

## The handoff object

| Field | Description |
|---|---|
| `id` | The handoff's ID, `h_` and 16 characters. |
| `session_id` | The session it's for. |
| `profile` | The profile's name. |
| `status` | `pending`, `done`, `cant`, `cancelled` or `expired`; for a login from the vault also `filled`, `refused` or `fill_failed`. See below. |
| `reason` | The reason the agent gave, or `credential` for a login from the vault. |
| `field` | For a login from the vault: `username`, `password` or `totp`. Left out otherwise. |
| `policy` | What the link asks for: `link`, `pin` or `signin`. The stricter of the profile's policy and `require`. |
| `origin` | The origin of the page in front when the handoff opened, such as `https://github.com`. Never the path. Left out when there was none. |
| `url` | The link for the person. Only in the response that created it. |
| `expires_at` | When the link stops working, in UTC. |
| `expires_in` | Seconds until then (900). Only in the response that created it. |
| `note` | The person's note, or why the handoff was cancelled. Left out when empty. |
| `until_url` | The agent's `until_url`, echoed. Left out when none. |
| `until_url_reached` | `true` when the handoff ended because the tab reached `until_url`. Left out otherwise. |
| `notified` | `true` when BrowserPier queued a webhook notification for this handoff. Only in the response that created it; left out otherwise. |
| `message` | What the agent should do next, in plain words. |

### Statuses

| `status` | Meaning | Next step |
|---|---|---|
| `pending` | Waiting for the person. | Wait again. |
| `done` | The person handed back, or the tab reached `until_url`. | Re-read the page, then carry on. |
| `cant` | The person tapped **Can't do this**. | Stop the task and report back. |
| `cancelled` | The browser stopped, five wrong PINs were entered, or the agent withdrew it. `note` says which. | Re-read the page before acting. |
| `expired` | The 15 minutes ran out. | Re-read the page, then ask again or report back. |
| `filled` | A login from the vault: BrowserPier filled the field. You can't read it; it reads `<hidden>` wherever the page shows it. | Re-read the page, then carry on. |
| `refused` | A login from the vault: the person said **No**. | Carry on without it, or stop and report back. Don't ask again. |
| `fill_failed` | A login from the vault: the fill didn't work. `note` says why. | Re-read the page before acting. |

## Over MCP

| Tool | Does |
|---|---|
| `request_handoff` | Opens a handoff. Clients that can show links to their user show it, and the call waits up to 4 minutes for the hand-back. Other clients get the link to pass on. |
| `wait_for_handoff` | Waits again while the handoff is pending. |
| `cancel_handoff` | Withdraws it. |
| `fill_credential` | Asks for a login from the vault, as `POST /api/sessions/{id}/credential`. The client is asked to show the link with BrowserPier's own words, as for `request_handoff`. Under **Always** it fills at once and says `filled` (or `fill_failed`, and why). |
