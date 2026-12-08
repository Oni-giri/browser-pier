# Importing cookies into a profile

You can seed a BrowserPier profile with logins you already have in your own browser instead of signing in again inside BrowserPier. Cookie import is **admin-only in the web UI** (**Profiles → Import cookies**); agents have no API route or MCP tool for it.

> Only import a file you exported yourself. A file from someone else signs this profile into their account. Cookies moved from another device and network can trigger a new sign-in, a security alert or a locked account, and sessions bound to the device they were made on won't work here. This profile's location and language follow its proxy or your server, not your computer.

## Exporting from your browser

To move logins from one BrowserPier profile to another, export them from the first with **Export cookies (JSON)** in its ⋯ menu, decrypt the file with `age -d`, and import the JSON here (see [Export a profile's cookies for Playwright](https://browserpier.com/docs/guides/export-cookies/)). To copy a whole profile, use **Export profile** instead.

BrowserPier automatically detects three formats (up to 5 MiB):

### 1. Cookie-Editor / EditThisCookie JSON (cookies only)

1. Open the specific site you want to seed — avoid exporting your entire browser's cookies.
2. Open the **Cookie-Editor** (or **EditThisCookie**) extension on that site and click **Export → Export as JSON**.
3. Save the JSON array to a file (for example `site-cookies.json`).

Tip: exporting only the sites you need keeps the file small, avoids hitting the per-profile cookie cap, and limits how many accounts are exposed in the export file. Delete the export file from your computer after importing.

### 2. Playwright `storageState` (cookies and `localStorage`)

If you already automate a browser with Playwright (or want to carry over both cookies and `localStorage` for single-page apps), export its storage state:

```js
await context.storageState({ path: "state.json" });
```

```python
context.storage_state(path="state.json")
```

Note: newer Playwright versions can include `indexedDB` entries in `storageState`; BrowserPier ignores `indexedDB` and shows how many entries were skipped during review.

### 3. Netscape `cookies.txt` (cookies only)

Any standard Netscape `cookies.txt` exporter works, including `#HttpOnly_` prefixed lines for `HttpOnly` cookies (for example browser extensions such as "Get cookies.txt LOCALLY" or `curl` cookie jars).

Other custom formats (such as Obscura's `http_only` / `[key, value]` JSON format) are refused.

## Importing in BrowserPier

1. Sign in to the BrowserPier web UI and open **Profiles → Import cookies**.
2. Choose your exported file and click **Review domains**. The upload is streamed in memory only and never written to disk; it stays available to your admin session for up to 10 minutes.
3. Review the detected format, skipped items, and per-domain summary. **Every domain starts unticked** — tick only the domains this profile actually needs.
4. Choose a destination:
   - **New profile (recommended):** creates a fresh profile using your default settings. If anything fails during import, the new profile is deleted so nothing partial is left behind.
   - **Existing stopped profile:** merges into a stopped profile. Cookies with the same name, domain, and path are replaced; unrelated cookies and other `localStorage` keys are kept.
5. Click **Import selected**. BrowserPier writes the selected cookies and `localStorage` through a short-lived offline Chromium container (`BROWSERPIER_NO_NETWORK=true` — no outbound connections and no geo lookup) and closes Chromium gracefully so the profile flushes to disk.

## Limits

To stay safely below Chromium's own eviction thresholds (~3,300 cookies total / ~180 per registrable domain), BrowserPier refuses an import before writing anything if existing plus selected cookies (minus replacements) would exceed:

- **3,000 cookies** in total
- **150 cookies** per registrable domain
- **5 MiB** per origin and **20 MiB** total for `localStorage`

## What won't transfer

- **Session cookies:** cookies without an expiry (`expires: -1` in Playwright, `session: true` in Cookie-Editor, or expiry `0` in `cookies.txt`) cannot be imported because Chromium discards session cookies when the offline import browser stops. They are dropped and counted on the review screen.
- **Device-bound sessions:** sessions bound to your desktop's hardware key, TPM, passkey, or Chrome's Device Bound Session Credentials (DBSC) won't transfer to a different browser/device.
- **IP- or device-checked logins:** moving cookies from your laptop to a VPS or proxy exit can trigger a fresh sign-in prompt, a security alert, or a verification step. If that happens, open the profile's live view (or handoff link) and complete the sign-in once inside BrowserPier.
