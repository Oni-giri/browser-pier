---
title: Export a profile's cookies for Playwright
description: Download a stopped profile's cookies and localStorage as an encrypted Playwright storageState file, decrypt it with age and load it into a Playwright browser context.
---

You can take a profile's logins out of BrowserPier as a Playwright `storageState` file: its cookies and `localStorage` for the sites you choose. Load it into a Playwright browser context to run a script signed in, or import it into another profile with **Import cookies**.

**Before you start:**

- You're signed in to the web UI as the admin. Agents can't export cookies: no API route or MCP tool reads them out of a profile.
- The profile's browser is stopped. Stop it from its ⋯ menu with **Stop browser**.
- You have [age](https://age-encryption.org) on the computer that will use the file (`brew install age`, `apt install age`, or a release from its site).

:::caution
The file signs whoever has it, and its passphrase, into the profile's accounts on every site you tick. Tick only the sites you need, keep the passphrase out of the same place as the file, and delete the decrypted JSON when you're done.
:::

## 1. Read the profile's cookies

In **Profiles**, open the profile's ⋯ menu and choose **Export cookies (JSON)…**.

BrowserPier holds the profile, so nothing can start it meanwhile, and starts a short-lived browser for it with no network. It reads the cookies from that browser, stops it, then reads `localStorage` from a private copy of the browser's files. This takes a few seconds. A `start_browser` call for the profile gets `409` until it's done.

A dialog lists the profile's sites by registrable domain (`github.com` for `api.github.com` and `gist.github.com`), each with its cookie count and whether it has `localStorage`. Every site starts unticked.

The dialog also says when:

- **localStorage was left out:** the profile's `localStorage` is over 64 MiB, or couldn't be read safely. The file then holds cookies only.
- **No session cookies came back after the browser stopped:** sites that keep you signed in with a session cookie will ask you to sign in again.

## 2. Download the encrypted file

Tick the sites you need, type a passphrase of at least 10 characters twice, and choose **Download encrypted file**. The download is named like `github-cookies-2026-12-08.json.age`.

The file is encrypted with age as BrowserPier writes it. There is no unencrypted download, and nothing is written to the server's disk. If the download is cut off, the file won't decrypt.

What you read stays in memory for your admin session only, for 10 minutes, until you download it or sign out. After that, or from another device, choose **Export cookies (JSON)…** again.

## 3. Decrypt it with age

```sh
age -d -o github-state.json github-cookies-2026-12-08.json.age
```

age asks for the passphrase, then writes the Playwright `storageState` JSON:

```json
{
  "cookies": [
    {
      "name": "user_session",
      "value": "…",
      "domain": "github.com",
      "path": "/",
      "expires": 1812345678,
      "httpOnly": true,
      "secure": true,
      "sameSite": "Lax"
    }
  ],
  "origins": [
    {
      "origin": "https://github.com",
      "localStorage": [{ "name": "theme", "value": "dark" }]
    }
  ]
}
```

Cookies are as Playwright writes them for Chromium: `expires` is `-1` for a session cookie, `sameSite` is `Strict`, `Lax` or `None`, and a partitioned cookie has `partitionKey` (its top-level site) and `_crHasCrossSiteAncestor`.

## 4. Load it into Playwright

Pass the file as `storageState` when you create a browser context:

```ts
import { chromium } from 'playwright';

const browser = await chromium.launch();
const context = await browser.newContext({ storageState: 'github-state.json' });
const page = await context.newPage();
await page.goto('https://github.com/');
```

```python
from playwright.sync_api import sync_playwright

with sync_playwright() as p:
    browser = p.chromium.launch()
    context = browser.new_context(storage_state="github-state.json")
    page = context.new_page()
    page.goto("https://github.com/")
```

To seed another BrowserPier profile instead, upload the decrypted JSON with **Profiles → Import cookies**. Import drops session cookies, as it does for any file.

## If something goes wrong

| What you see | What to do |
|---|---|
| **Stop github's browser before exporting its cookies.** | The browser is running. Stop it, then export. |
| **github is busy right now. Try again in a moment.** | The profile is being exported or imported. Wait for that to finish. |
| **Reading github's cookies was stopped. Try again in a moment.** | BrowserPier was shutting down while it read the profile. Export again once it's back. |
| **That export expired (exports are kept for 10 minutes). Choose Export cookies (JSON) again.** | Choose **Export cookies (JSON)…** again, from the same device. Signing out also drops an export that wasn't downloaded. |
| **Use a passphrase of at least 10 characters.** | Type a longer passphrase, in both boxes. |
| `age: error: incorrect passphrase` | The passphrase is wrong. Try again, or export again with a new one. |
| `age: error: failed to decrypt and authenticate payload chunk, file may be corrupted or tampered with` | The download was cut off. Delete the file and what age wrote, then download again. |
| A site asks you to sign in again in Playwright | Sites can tie a login to its device or network, or to a session cookie that didn't survive the stop. Sign in once in the Playwright context. |

## Related

- [Hand a browser to a person](/docs/guides/handoff/), to sign in inside BrowserPier instead.
- [Sessions API](/docs/reference/sessions/), for starting and stopping a profile's browser.
