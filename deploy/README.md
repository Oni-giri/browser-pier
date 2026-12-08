# Installing BrowserPier on a server

BrowserPier runs as one container. It starts a browser container per running profile through the host's Docker, from its own browser image. These steps are for a fresh Linux VPS or home server with Docker and the Compose plugin. For Umbrel, see `../umbrel/`.

**You need:**
- Docker 24 or newer with Docker Compose 2.20 or newer (`docker compose version`)
- about 1–2 GB of RAM per browser you'll run at once
- a few GB of disk for profiles, plus up to 2 GB for session recordings if you turn them on (Settings sets how much; 1 GB of the disk is always left free)

## Choose how you'll reach it

1. **Tailscale or another VPN (recommended).** BrowserPier is reachable only on your tailnet: nothing but the live-view port faces the internet, and handoff links work from your phone as long as it's on the tailnet. Plain HTTP is fine there; handoff links accept it from private and Tailscale addresses.
2. **A domain, with Caddy** (`--profile https`). Caddy gets and renews a certificate. Use this to reach BrowserPier from anywhere, phones off your VPN included.
3. **Your own reverse proxy**, if the server already runs one. See [Behind your own proxy](#behind-your-own-proxy).

Over the public internet, use HTTPS: a handoff link opened over plain HTTP from outside your network asks for nothing and opens nothing.

## Install

```sh
umask 077   # .env and ./data hold secrets: yours only
mkdir browserpier && cd browserpier
release=https://github.com/Oni-giri/browser-pier/releases/latest/download
curl -fsSLO $release/docker-compose.yml
curl -fsSLO $release/Caddyfile
curl -fsSL  $release/env.example -o .env
install -d -m 700 data
```

These come from the latest release and run that release. The files on the `main` branch are for development and may need a newer image than the latest release.

Edit `.env`:
- **`PUID`, `PGID`:** your user (`id -u`, `id -g`). `./data` belongs to it, and the browsers run as it.
- **`DOCKER_GID`:** the Docker socket's group (`stat -c %g /var/run/docker.sock`).
- **`BROWSERPIER_PUBLIC_URL`:** how you'll open BrowserPier, e.g. `https://pier.example.com` or `http://100.101.102.103:7437`.
- **`BROWSERPIER_WEBRTC_IPS`:** the address live viewers reach this server at: its public IP, or its Tailscale IP.
- **With Caddy:** `BROWSERPIER_DOMAIN`, a DNS name already pointing at this server.
- **With Tailscale:** `BROWSERPIER_BIND`, the server's Tailscale address (`tailscale ip -4`), so the app listens there.

Then start it:

```sh
docker compose up -d                   # Tailscale, or your own proxy
docker compose --profile https up -d   # with Caddy
```

**On Debian 13 or later,** add `--profile apparmor` to either, as in `docker compose --profile https --profile apparmor up -d`, so browsers keep an AppArmor profile: see [AppArmor](#apparmor). Not with rootless Docker or Podman.

BrowserPier pulls its browser image the first time a profile starts.

## First run

Unless you set `BROWSERPIER_ADMIN_PASSWORD`, BrowserPier asks you to choose the admin password:
1. Get the one-time setup code from the log: `docker compose logs browserpier | grep setup_code`.
2. Open BrowserPier and enter the code and your password. The setup page then disappears.

The code keeps a stranger who reaches a fresh server first from claiming it.

Next:
- **Settings:** set a **handoff PIN**. Handoff links ask for it by default, and agents can't open one while it's unset.
- **Agents:** create a token per agent. Tokens can also be managed from the command line: `docker compose exec browserpier browserpier token create NAME [-profiles a,b] [-vault-fills]`, `token list`, `token revoke ID`. `-vault-fills` lets the agent ask you to fill passwords and 2FA codes from the vault (Settings → Vault), each use approved by you; it is off by default, and `token set ID -vault-fills=true|false` changes it later. Turning it off cancels the token's open approvals within seconds.
- **On a public server:** turn on [two-step sign-in](#two-step-sign-in).

## Two-step sign-in

Optional, off until you turn it on: after the password, BrowserPier asks for a 6-digit code from an authenticator app on your phone (Google Authenticator, Aegis, 1Password, Bitwarden or any other app for time-based codes).

- **Turning it on:** Settings → Admin account → Two-step sign-in → Turn on. Enter your password, scan the QR code (or type the key shown under it), and enter the app's code. Every other signed-in browser is signed out. You then see **ten recovery codes, once**: save them apart from your password. Each signs in once in place of a code.
- **What it protects:** signing in to BrowserPier, and handoff links whose policy is **Full sign-in**, which ask for the admin sign-in. A browser already signed in isn't asked again.
- **What it doesn't:** agent tokens (the API, CDP and MCP), and handoff links with the **Link + PIN** or **Link only** policy. Those never ask for a code.
- **Limits:** five wrong codes end a sign-in attempt; five from one address in five minutes lock code entry there for five minutes; and at most ten wrong app codes a day from browsers that have never signed in, from everywhere together, after which only recovery codes and your usual browsers get in, for 24 hours from the tenth. This account-wide count is kept in the database, so restarting BrowserPier doesn't clear it. A wrong code after a right password is logged as a warning: somebody knows your password, so change it.
- **Turning it off, a new phone, new recovery codes:** Settings → Two-step sign-in → Manage, with your password and a code (or a recovery code).
- **Lost the phone and the recovery codes:** reset it from the server, which needs no password, since whoever can run commands there already controls BrowserPier:

  ```sh
  docker compose exec browserpier browserpier 2fa reset
  ```

  The password alone signs in again at once; signed-in browsers stay signed in. `browserpier 2fa status` says whether it's on and how many recovery codes are left.

Changing `BROWSERPIER_ADMIN_PASSWORD` resets the password but **not** two-step sign-in: use the command above for that. The app's secret is stored in the database as it is (the server needs it to compute codes), so keep `./data` as private as the rest of it.

## Firewall

| Port | Open to | What |
|---|---|---|
| 80, 443 (TCP; 443 UDP too) | everyone | Caddy, if you use it |
| 7438 UDP and TCP | the people who watch or take over browsers | live views (WebRTC) |
| 3478 UDP and TCP | the people who watch or take over browsers | the bundled TURN server, if you use it |
| 7437 TCP | **nobody on the internet** | the app; Caddy or your proxy reach it locally, Tailscale on the tailnet |

Browser containers publish no ports. They're reached only through BrowserPier, behind its token checks.

## The Docker socket

BrowserPier starts browsers through `/var/run/docker.sock`, and **anything that can use the Docker socket controls the host**. A flaw in BrowserPier could therefore become a way into the server. What limits that:
- BrowserPier starts containers only from its own browser image. Browsers run without capabilities beyond what Chromium's sandbox needs, with no-new-privileges, seccomp, and no published ports.
- Right before each container is created, BrowserPier checks its whole definition against a fixed list of what its containers may get, and refuses anything else (a device, another folder, a host namespace, a published port). That catches mistakes in BrowserPier itself; it doesn't contain a BrowserPier that has been taken over, which holds the socket anyway. A refusal fails the browser's start with an error naming the setting: please report it.
- The orchestrator image is distroless and runs as your user, not root.

Still:
- Prefer a server or VM that runs nothing more sensitive.
- Keep BrowserPier behind Tailscale where you can.
- Keep it up to date.

## AppArmor

On Ubuntu and Debian, Docker confines containers with its AppArmor profile, `docker-default`. That profile has no rule for user namespaces, which Chromium's sandbox needs. Under AppArmor 4 without Ubuntu's own user namespace restriction (Debian 13 and later), Docker 29.1 and earlier write it so that it refuses them: Chromium aborts with `Check failed: … Permission denied (13)`. Docker 29.9 pins its profile to an older AppArmor ABI that doesn't mediate user namespaces, so the sandbox works under it. Ubuntu and Debian 12 aren't affected.

So BrowserPier has an AppArmor profile of its own, `browserpier`: Docker's, plus user namespaces. Loading it takes root on the host. **On Debian 13 and later, add `--profile apparmor`** to `docker compose up`, for example `docker compose --profile https --profile apparmor up -d`, and keep it on later `up`s so updates of the profile get loaded. That runs the compose file's `apparmor` service once, from the browser image, as root with only `CAP_MAC_ADMIN`, no network and a read-only root, with the host's `/sys/kernel/security` and `/etc/apparmor.d` mounted. Where the profile is needed, it loads it and installs it as `/etc/apparmor.d/browserpier`, so the host loads it again at boot. Anywhere else it says why it isn't needed and does nothing. BrowserPier starts after it either way, and `docker compose logs apparmor` says what it did, in a line starting `BrowserPier AppArmor:`. **On Umbrel**, the app's `pre-start` hook does the same at every start of the app, without installing the profile, and its line goes to umbreld's journal.

The `apparmor` service needs rootful Docker and a host with `/etc/apparmor.d`. Leave it off with rootless Docker or Podman (which apply no AppArmor profile to containers anyway), on hosts without AppArmor, and on Docker Desktop: there Compose can't create it, and `up` fails with an error about `/etc/apparmor.d`.

At start, unless `BROWSERPIER_BROWSER_APPARMOR` names a profile, BrowserPier picks the browsers' AppArmor profile. Where Docker uses its stock profile, and the host has no Ubuntu restriction or is a remote `DOCKER_HOST`, it starts a short-lived container from its browser image, with the browsers' settings, to check where Chromium's sandbox works, in this order:
1. **`browserpier`**, if it's loaded.
2. **Docker's `docker-default`** (Debian 12, or a remote Ubuntu).
3. **None** (`unconfined`), with a warning in the log. The seccomp profile, dropped capabilities and no-new-privileges still apply. BrowserPier did this on Debian 13 before it had a profile of its own, so a server updated without the `apparmor` service keeps working.

The check needs the browser image, which BrowserPier doesn't pull when it starts: if it isn't there yet, the first browser start pulls it and checks. If a check can't tell (Docker not answering, say), browsers run without a profile for now, and BrowserPier checks again before the next browser starts. If the chosen profile is unloaded later (`apparmor_parser -R`, or a host restart when it isn't installed in `/etc/apparmor.d`; on Debian 13, `systemctl reload apparmor` leaves it loaded), the next browser start fails to apply it, and BrowserPier checks again and tries once more. Unloading also leaves running browsers unconfined at once, and loading the profile again doesn't confine them again: restart them (stop and start their profiles). Until then `docker inspect` still names `browserpier`. If nothing works, BrowserPier logs an error: user namespaces are probably turned off on the host. On Ubuntu, and with a default profile you set for the daemon, browsers keep Docker's profile, unchecked. The log says what was chosen and, when it isn't `browserpier`, why `browserpier` failed (usually not loaded: Docker couldn't apply it).

**To load the profile yourself** instead of through the service (with your own compose file, or on Ubuntu, where the service doesn't), as root on the Docker host, from the release's browser image:

```sh
docker run --rm --entrypoint cat ghcr.io/oni-giri/browser-pier-chromium:<version> \
  /usr/share/browserpier/apparmor/browserpier > /etc/apparmor.d/browserpier
apparmor_parser -r /etc/apparmor.d/browserpier
```

Then restart BrowserPier so it checks again, or set `BROWSERPIER_BROWSER_APPARMOR=browserpier` (on Ubuntu, BrowserPier only uses it if you do). `aa-status | grep browserpier` shows it's loaded (in enforce mode), `docker inspect -f '{{.AppArmorProfile}}' <browser container>` shows a browser started under it, and `ps -eo pid,label,args | grep browserpier` shows its processes confined, as `browserpier (enforce)`. To remove it: `apparmor_parser -R /etc/apparmor.d/browserpier && rm /etc/apparmor.d/browserpier`.

## Behind your own proxy

Proxy everything to `127.0.0.1:7437`, WebSockets included (CDP and the live view use them). Pass the real client address and scheme. Keep query strings out of your logs, error logs included: agents that can't set headers connect to `/cdp/…` with a `?ticket=`. A ticket is single-use and lasts a minute, but there's no reason to log it. The shipped `Caddyfile` shows how for Caddy.

Caddy: start from the shipped `Caddyfile`, with `reverse_proxy 127.0.0.1:7437`.

nginx:

```nginx
server {
    server_name pier.example.com;
    listen 443 ssl;
    # ssl_certificate …
    access_log off;
    client_max_body_size 8g;   # profile imports
    location / {
        proxy_pass http://127.0.0.1:7437;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 1h;     # long-polls and live views
        proxy_buffering off;       # exports stream as they're made
    }
}
```

BrowserPier believes `X-Forwarded-For` and `X-Forwarded-Proto` only from `BROWSERPIER_TRUSTED_PROXIES`. In the compose file that's Caddy's fixed address, `10.247.74.3`. With Docker, a proxy on the host reaches BrowserPier from the compose network's gateway: set `BROWSERPIER_TRUSTED_PROXIES=10.247.74.1` in `.env`. Under rootless Podman, every connection to a published port seems to come from the container's own address, so there's no telling your proxy from anyone else; use the bundled Caddy there.

## TURN: live views from restrictive networks

Live views connect straight to this server on port 7438, over UDP or TCP. Some networks block UDP and connections to unusual ports: corporate Wi-Fi, some mobile carriers, hotels. From there the live view and handoff links never connect. A TURN server fixes that: the viewer reaches it on a port its network allows, and it relays the stream.

TURN is optional. A viewer is given the TURN server, with credentials, only once it has passed the live view's own checks: the admin's sign-in, or an open handoff link in the browser that opened it.

### The bundled coturn

1. In `.env`, set a secret (make one with `openssl rand -hex 32`) and the URLs viewers reach this server at, by its domain or public IP, over UDP and TCP:
   ```sh
   BROWSERPIER_TURN_SECRET=6f1c…   # the output of openssl rand -hex 32
   BROWSERPIER_TURN_URLS=turn:pier.example.com:3478?transport=udp,turn:pier.example.com:3478?transport=tcp
   ```
2. Start it with the `turn` profile too: `docker compose --profile https --profile turn up -d` (or `--profile turn` alone).
3. Open 3478 UDP and TCP to the people who watch or take over browsers.

What it does:
- **Credentials of their own:** each viewer (a signed-in browser, a handoff link) gets a username and password made from the secret. The username names the viewer the same way every time, without saying who it is, so coturn's per-user quota of 40 relays holds one viewer however often it asks (300 in all).
- **Expiry stops new relays, not open ones:** the credentials open no new relay after 12 hours for the admin's live view, or a minute after the link expires for a handoff. coturn checks them only when a relay is set up, so a relay already open keeps working past that, until it's closed. BrowserPier hangs up a handoff's live view itself when the handoff ends, and with this coturn a relay leads nowhere but BrowserPier, so that costs little.
- **No open relay:** coturn relays only to BrowserPier's address on the compose network (`….2`, which is advertised to viewers too: `BROWSERPIER_TURN_PEER_IPS`), and only over UDP. The allowed address covers all its ports, so it's the UDP-only relaying (no TCP relays) that keeps BrowserPier's web app out of reach. Every other address is refused: this host, your LAN, other containers, the internet. Its relay ports aren't published.
- **Locked down:** no capabilities but the one its binary needs to start, no privilege gain, a read-only filesystem, and no answers to unauthenticated STUN requests.
- **Still end-to-end encrypted:** the stream and your input stay encrypted (DTLS-SRTP) between the viewer and BrowserPier. coturn only passes the packets on.

### Port 443 and TLS

TURN over TCP on 3478 gets through networks that only block UDP. The strictest allow nothing but HTTPS: TCP 443, sometimes inspected for TLS. Those need `turns:` on port 443, and Caddy already holds 443 on this server. For them, use a TURN server on another machine or IP address with TLS on 443 (coturn's `tls-listening-port=443` and a certificate for its name), or a TURN service that offers `turns:…:443`, as below.

### Another TURN server

Set `BROWSERPIER_TURN_URLS` to its URLs, and one of:
- `BROWSERPIER_TURN_SECRET`, its shared secret for the TURN REST API (coturn's `use-auth-secret` and `static-auth-secret`; many services support it). Prefer this.
- `BROWSERPIER_TURN_USERNAME` and `BROWSERPIER_TURN_PASSWORD`, for a service that only gives a fixed login. Every viewer's browser gets that login, and it works for anyone it leaks to until you change it.

The TURN server must reach this server on 7438 UDP, where it relays to. Anyone BrowserPier gives credentials to can relay through it to whatever it allows, and an open relay already set up outlives the credentials' expiry, so lock it down:
- **Best, if it serves only BrowserPier:** deny every peer but this server, as the bundled one does. In coturn, `denied-peer-ip=0.0.0.0-255.255.255.255` and `denied-peer-ip=::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff`, then `allowed-peer-ip=` this server's address (allowed wins over denied).
- **At the least:** deny every private and local range, so it can't be used to reach the networks it sits on: `denied-peer-ip` for `0.0.0.0-0.255.255.255`, `10.0.0.0-10.255.255.255`, `100.64.0.0-100.127.255.255`, `127.0.0.0-127.255.255.255`, `169.254.0.0-169.254.255.255`, `172.16.0.0-172.31.255.255`, `192.168.0.0-192.168.255.255`, `::1`, `fc00::-fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff` and `fe80::-febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff`, plus `no-multicast-peers`, never `allow-loopback-peers`.
- **Either way:** `no-tcp-relay`, since allowed addresses cover every port, and a `user-quota` (BrowserPier gives each viewer its own user, so it applies per viewer) and `total-quota`.

### Checking it works

Add `?ice=relay` to a live view's address (`https://pier.example.com/profiles/google?ice=relay`), or to a handoff link's once it's open (after the PIN), and reload. That page connects only through TURN: if the video plays, TURN works. Without it, a viewer connects directly where it can and through TURN only where it must.

## Upstream proxies

Pages can leave through an upstream proxy, such as a residential one: set it per profile under Advanced, or as the default for new profiles in Settings. It's a URL with the scheme, credentials, host and port, and nothing else:

```
http://user:password@proxy.example.net:8080      # also https:// and socks5://
```

Percent-encode a reserved character in the user name or password (`@` is `%40`, `:` is `%3A`). For `socks5://` each may be at most 255 bytes, and an `http`/`https` user name can't hold a colon. Time zone and language follow where the proxy exits.

**One exit per profile: `{sticky}`.** Many providers keep a client on one exit IP while it sends the same session code, in the user name or the password. Write `{sticky}` where the code goes and each profile fills in a code of its own (8 lowercase letters and digits), kept until you choose **New exit IP** in its ⋯ menu. So one default proxy in Settings gives every profile its own exit, instead of all sharing one. For example, with IPRoyal, whose session code goes in the password and must be 8 characters:

```
http://USERNAME:PASSWORD_country-de_session-{sticky}_lifetime-30m@geo.iproyal.com:12321
```

Oxylabs takes it in the user name: `http://customer-USERNAME-cc-DE-sessid-{sticky}-sesstime-1440:PASSWORD@pr.oxylabs.io:7777`. Check your provider's current documentation for its syntax.

How long an exit is kept is the provider's choice, not BrowserPier's: often minutes unless the URL asks for longer (by default Oxylabs ends a session after 10 minutes, or after 60 seconds without a request; `sesstime` asks for up to 24 hours), and a session moves to another IP when its exit goes offline. So `{sticky}` asks for a stable exit; it can't guarantee one. While the country stays the same, a profile keeps its time zone anyway.

## Settings

Set in `.env` and passed through by `docker-compose.yml`. Add any other variable from this list to its `environment:`. An empty value means unset.

Leave `BROWSERPIER_LISTEN` and `BROWSERPIER_WEBRTC_PORT` alone with this compose file: its port mappings and the Caddyfile expect 7437 and 7438. To serve the app on another host port, change only the left side of `7437:7437`. To move the live-view port, set `BROWSERPIER_WEBRTC_PORT` and change both sides of both `7438` mappings, since viewers are told the port BrowserPier listens on.

| Variable | Default | What |
|---|---|---|
| `BROWSERPIER_PUBLIC_URL` | the address used | How people and agents reach BrowserPier. An https URL makes cookies Secure. |
| `BROWSERPIER_WEBRTC_IPS` | every local address | Addresses advertised to live viewers. Pages can't open them, as they're this server's own. |
| `BROWSERPIER_WEBRTC_PORT` | 7438 | The live-view port, UDP with TCP as the fallback. |
| `BROWSERPIER_TURN_URLS` | unset | TURN servers live viewers may relay through, comma-separated: `turn:host:3478?transport=udp`, `turn:host:3478?transport=tcp`, `turns:host:443`. See [TURN](#turn-live-views-from-restrictive-networks). |
| `BROWSERPIER_TURN_SECRET` | unset | The TURN server's shared secret (coturn's `static-auth-secret`), at least 16 characters. Each viewer gets credentials made from it, which expire. |
| `BROWSERPIER_TURN_USERNAME`, `BROWSERPIER_TURN_PASSWORD` | unset | Instead of a secret: one fixed TURN login that every viewer gets. |
| `BROWSERPIER_TURN_PEER_IPS` | BrowserPier's address on the compose network (compose only) | Where the TURN server reaches this server, advertised to viewers besides `BROWSERPIER_WEBRTC_IPS`. |
| `BROWSERPIER_ADMIN_PASSWORD` | unset | The admin password. It wins over one changed in the UI. |
| `BROWSERPIER_RAM_LIMIT_PERCENT` | 70 | The share of host memory all browsers may use together. Unset: set in Settings. A new browser must also fit in what the host has free, other apps included. Past either, the longest-idle browser no agent is using is stopped to make room, or the start is refused. `0`: no limit, but the host is still checked. |
| `BROWSERPIER_FILES_LIMIT_MB` | 1024 | The cap on each profile's downloads and uploads. |
| `BROWSERPIER_TRUSTED_PROXIES` | none (Caddy's `10.247.74.3` in compose) | Proxies whose `X-Forwarded-*` headers are believed: addresses, CIDRs, or `private`. |
| `BROWSERPIER_NET` | `10.247.74` | The compose network's first three numbers (compose only). |
| `BROWSERPIER_VERSION` | the release the files came from | The image tag (compose only): a release such as `0.1.0` stays put, `latest` follows each release, `edge` follows the main branch. |
| `BROWSERPIER_COOKIE_SECURE` | auto | `always` or `never` to override. |
| `BROWSERPIER_GEOIP_URL` | `https://ifconfig.co/json` | How browsers find their exit location, to match time zone and language. It follows a redirect only on its own host (http → https on the same port or on 443 allowed, never back), three at most. `off` disables it, and with it the Test button next to proxy fields, which looks the exit up the same way, from a short-lived browser-image container. |
| `BROWSERPIER_BLOCKLIST_URLS` | Peter Lowe's ad servers and EasyPrivacy | The ad and tracker domain lists that profiles with Block ads and trackers on block, separated by commas or spaces; `none` for none. Hosts-format lists, Adblock Plus `||name^` rules and `@@||name^` exceptions (which take that name and the listed names under it out of the set) are read; other rules are skipped. Downloaded into `<data dir>/blocklists/` and checked again every 4 days. |
| `BROWSERPIER_LISTEN` | `:7437` | The app's address inside the container. |
| `BROWSERPIER_BROWSER_IMAGE` | this release's | The browser image. Only BrowserPier's own. |
| `BROWSERPIER_DATA_DIR` | `/data` | The database and one folder per profile, inside the container. Keep the `./data:/data` mount. |
| `BROWSERPIER_HOST_DATA_DIR` | detected | The data folder's path on the host, if detection fails. |
| `BROWSERPIER_USERNS_MODE` | unset | `keep-id` under rootless Podman (or `keep-id:uid=…,gid=…`; keep-id's options are `uid`, `gid` and `size`, each at most once, as numbers). Nothing else is accepted: BrowserPier refuses to start with any other value, `host` included. |
| `BROWSERPIER_BROWSER_APPARMOR` | unset | The browser containers' AppArmor profile. Unset, BrowserPier picks one: see [AppArmor](#apparmor). Set, that profile is used as it is, unchecked: `browserpier`, `unconfined`, or one of your own. A named profile that isn't loaded makes every browser fail to start, with an error saying so. |
| `BROWSERPIER_VAULT_URL` | unset | The vault's address: see [Vault](#vault). Set, it wins over Settings → Vault, which shows it locked. |
| `BROWSERPIER_VAULT_EMAIL` | unset | BrowserPier's vault account's email. |
| `BROWSERPIER_VAULT_CLIENT_ID` | unset | That account's personal API key `client_id` (`user.` then its ID). |
| `BROWSERPIER_VAULT_CLIENT_SECRET` | unset | That API key's `client_secret`. Never logged or shown. |
| `BROWSERPIER_VAULT_MASTER_PASSWORD` | unset | That account's master password, which unlocks its keys. Never logged or shown. |
| `BROWSERPIER_STOP_BROWSERS_ON_EXIT` | `false` | `true` stops every browser when BrowserPier stops. Otherwise they keep running through an update. |

BrowserPier sets the browser containers' own settings itself, from each profile and session; they aren't for `.env`. One of them says what a browser runs for its session's mode: `BROWSERPIER_MODE` (`api` or `visual`). A Visual-mode browser turns on Chromium's accessibility, published on the private session bus inside its container (the one its file chooser portal is on), for `visual_snapshot` and clicks by ref (PROJ-150); an API-mode one doesn't. It is fixed when the session starts. The full list is in `images/chromium/README.md`.

## Notifications

BrowserPier can tell one webhook when a person is needed, so a handoff asked by a headless or scheduled agent (one with no chat to pass the link through) still reaches you. Set it in **Settings → Notifications**, signed in as the admin. No agent can read or change it, and no environment variable sets it.

- **URL:** `https://`, or plain `http://` only when every address its host resolves to is on this machine or its local network (loopback, `10/8`, `172.16/12`, `192.168/16`, `fc00::/7`, `100.64/10`), for a LAN endpoint such as Home Assistant. No user name or password in it, at most 2,048 bytes. Never a link-local address (`169.254.0.0/16`, `fe80::/10`: a VPS's metadata endpoint), multicast, broadcast or unspecified, over either scheme. The address is checked again on every connection, on the address actually dialled, so a name that starts resolving elsewhere is refused then. BrowserPier connects directly: never through `HTTP_PROXY`, a profile's proxy or a browser.
- **Secret:** made by BrowserPier when the URL is first saved, 64 hex characters, shown once. Changing the URL keeps it; **Regenerate secret** makes a new one and shows it once. Saved, the URL is shown as its scheme and host only: a Slack or Discord webhook URL is itself a password.
- **Address for links:** links in the messages are built on `BROWSERPIER_PUBLIC_URL`, or, when it isn't set (on Umbrel, say), on this field. Never on the address an agent used. With neither, messages carry no link and say to open BrowserPier.
- The URL and the secret are stored in the database as they are (an HMAC key can't be hashed), like a proxy's password, and never logged. They aren't in profile exports; they are in a backup of `./data`.

### Events

| Event | When | On by default |
|---|---|---|
| `handoff.requested` | an agent asked for a handoff | yes |
| `handoff.expired` | nobody handed back within 15 minutes | yes |
| `handoff.cancelled` | five wrong PINs cancelled it (`cause: "wrong_pins"`) | yes |
| `browser.failed` | a browser failed to start, crashed, didn't close cleanly or was lost (`category`: `start_failed`, `crashed`, `unclean_close`, `lost`) | no |
| `watch.fired` | an agent's watch set with `webhook: true` fired: a doorbell, so a headless agent knows to read its events | no |
| `test` | **Send test** in Settings | |

Nothing is sent when a person hands back (done or can't), when a handoff ends by its `until_url`, when the agent withdraws it, or when its browser stops. At most 6 `handoff.requested` per profile are sent in 15 minutes; past that they are dropped and logged. `watch.fired` has its own limit of 6 per profile in 15 minutes, is sent once while the event that rang is unread, and is dropped once 32 events wait, so it never crowds out the others.

### The body

A JSON POST of a few hundred bytes, made only of BrowserPier's own words and typed fields:

```json
{
  "id": "5b0e9c1f0d6a4e2b9f3c7a8d1e2f3a4b",
  "event": "handoff.requested",
  "time": "2026-11-16T09:30:00Z",
  "profile": "google",
  "handoff_id": "h_4kq2…",
  "reason": "sensitive_input",
  "policy": "pin",
  "agent": "research-bot",
  "origin": "https://accounts.google.com",
  "expires_at": "2026-11-16T09:45:00Z",
  "url": "https://pier.example.com/h/…",
  "text": "BrowserPier · google: an agent needs you (Sign-in or payment). https://pier.example.com/h/…",
  "content": "BrowserPier · google: an agent needs you (Sign-in or payment). https://pier.example.com/h/…"
}
```

- `id` is the same on every try of one event, so a receiver can drop repeats.
- `text` and `content` are the same sentence: Slack's incoming webhooks show `text`, Discord's show `content`. It holds only fixed words, the profile's name, the reason and the link.
- `origin` is the page's scheme and host. The page chose it, so it is never part of the sentence, where a chat would make it a link.
- Never in it: the agent's `detail` (it reads untrusted pages and could be talked into writing "go to … and enter your password"; read it on the handoff page instead), the person's note, the agent's withdrawal note, `until_url`, page text, titles, paths or queries, or a browser's error or log.
- `handoff.expired` and `handoff.cancelled` carry the same fields with the profile's page as `url`, and `cause` for cancelled. `browser.failed` carries `profile`, `category` and the profile's page as `url`.
- `watch.fired` carries `profile`, `watch_id` and `cursor` (the event's, for the agent's `GET …/events?after=`), and no `url`: never the watch's condition, a page's text or address, or the event itself. Its sentence reads `BrowserPier · google: an agent's watch fired (watch w_…, event 1796142600001). Open BrowserPier to see it.`

**The link.** For a handoff whose policy is **Link + PIN** or **Full sign-in**, `url` is the handoff's single-use link: opening it asks for the PIN or the admin password and unlocks nothing until then, so a chat app fetching it for a preview does no harm. For **One tap**, the first open would take the link, and a preview could do it, so `url` is the profile's page instead, which needs you signed in and shows the request with Done and Can't do this. Raise the profile's policy to get the link itself in the chat.

### Delivery

Each POST has 10 seconds, looking up the host and connecting included. 2xx is delivered. A network error, a timeout or a 5xx is tried again after 2 s and after 10 s. Before every try, the first included, the event is dropped if the webhook was changed or removed meanwhile, or, for `handoff.requested`, if the handoff has ended, its 15 minutes are up or its browser stopped. Anything else is final: 3xx (redirects aren't followed) and 4xx, 429 included. The answer's body isn't read. At most 4 POSTs are under way, **Send test** included, and 64 events wait; past that, events are dropped and logged. The queue is in memory: what waits when BrowserPier restarts is lost. **Send test** sends once, with no retry, and shows the status; with 4 POSTs already under way it doesn't wait and says the webhook is busy.

The log names the event, its `id`, the profile, the webhook's host and the status: never the URL's path, the secret, the signature or the body.

### Checking the signature

Every POST has `Content-Type: application/json`, `User-Agent: BrowserPier/<version>` and

```
BrowserPier-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256 of "<t>.<body>">
```

The key is the secret's 64 hex characters as text (not decoded), `<body>` the bytes received, and `t` is taken again for each try. Check it before trusting the body, with a constant-time compare and a 5-minute tolerance:

```go
func verify(secret, header string, body []byte, now time.Time) bool {
	var ts, sig string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || now.Sub(time.Unix(t, 0)).Abs() > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(sig), []byte(want))
}
```

To test a receiver: with the secret `0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef`, `t` = `1700000000` and the body `{"event":"test"}`, the header is `t=1700000000,v1=22751b8ccca2474a38721b544790f9a62e2ae990c0526953c05926e5d74c4899`. By hand:

```sh
printf '%s.%s' 1700000000 '{"event":"test"}' | openssl dgst -sha256 -hmac 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

### Slack and Discord

Their incoming webhooks don't check signatures; they show `text` (Slack) or `content` (Discord) and ignore the other fields.

- **Slack:** create an app with *Incoming Webhooks* on (api.slack.com/apps), add a webhook to a channel, and paste its `https://hooks.slack.com/services/…` URL.
- **Discord:** in the channel's *Integrations → Webhooks*, create one and paste its `https://discord.com/api/webhooks/…` URL.

Then **Send test**. Keep the channel private: anyone in it gets the links, and a **Link + PIN** link is only as safe as your PIN.

## Vault

BrowserPier can keep a login from your Vaultwarden (or Bitwarden) vault linked to a profile, so that, from a later version, it fills it into the profile's sites without the agent ever seeing the user name, password or code. This version links logins and checks the setup; it fills nothing yet.

1. **An account of its own.** Make a vault account for BrowserPier, say `browserpier@example.com`, with a long master password of its own. Never use your own account: BrowserPier sees everything the account sees.
2. **A collection, shared read-only.** In an organization, make a collection for the logins BrowserPier may use, add the account to the organization (and confirm it, from the organization's members), and give it **Can view, except passwords**, or **Can view**, on that collection. Never Can edit or Manage: the connection test warns if the account can change items. Only items in a confirmed organization's collections count; the account's own vault, the trash and other item types are ignored.
3. **Its API key.** Signed in as that account: Account settings → Security → Keys → **View API key**. Copy `client_id` (`user.…`) and `client_secret`.
4. **Settings → Vault.** Enter the vault's URL, the account's email, `client_id`, `client_secret` and the master password, Save, then **Test connection**: it says how many logins BrowserPier can use, and warns about writable collections or a clock off the vault's. Or set the `BROWSERPIER_VAULT_*` variables; each one set wins and shows locked in Settings.
5. **Link a login.** In a profile's **Edit settings**, under **Login**, choose the login and give it a label (`login 1` by default). Agents will see the label, never the item's name. Restart the browser if it's running.

- **URL:** `https://`, or plain `http://` only when every address its host resolves to is on this machine, its network or Tailscale (loopback, `10/8`, `172.16/12`, `192.168/16`, `fc00::/7`, `100.64/10`). No user name or password in it. BrowserPier checks each address it connects to and never follows a redirect.
- **Its device:** BrowserPier signs in as one device, `BrowserPier`, with an ID made once and kept in the database, so restarts send no new-device email. It appears in the account's devices.
- **Clock:** TOTP codes go by this server's clock. Keep it right (NTP); the test warns when it is more than 30 seconds off the vault's.
- **What is stored:** the settings, the client secret and the master password are stored in the database as they are (BrowserPier must use them), like a proxy's password, and never logged or shown back. They aren't in profile exports, which carry only each link's item ID and label; they are in a backup of `./data`. The account's unlocked keys stay in memory while BrowserPier runs; an item's values are fetched for each use and never kept.
- **Saved passwords:** a profile with a login starts its browser with Chromium's password manager off (a read-only policy in `./data/policies`), so the passwords saved in that profile's browser aren't offered any more. They come back if you unlink the login.

## Updating and backups

Set `BROWSERPIER_VERSION` in `.env` to the new release (see the [releases](https://github.com/Oni-giri/browser-pier/releases) and `CHANGELOG.md`), or to `latest` to follow every release, then:

```sh
docker compose pull && docker compose up -d   # with the same --profile options as when you installed
```

Running browsers keep running through an update, and the new orchestrator picks them up. If the update changed how browsers are started, it stops them instead, the usual way with logins kept, and they start afresh next time.

`./data` holds everything: the database, one folder per profile, with its logins, and `recordings/`, the session recordings of profiles with **Record sessions** on. Back it up like a password manager's vault: anyone with a copy can use those logins, and play the recordings, which show the pages agents worked on as a screenshot would. Recordings aren't encrypted apart from the data dir; leave `data/recordings` out of the copy (`--exclude=data/recordings`) if you don't want them in your backups.

Copy it only while nothing writes to it, or the copy may not open:
1. In BrowserPier, stop every running browser. `docker compose stop` doesn't: browsers keep running without the orchestrator.
2. `docker compose stop`, so the database is closed.
3. Copy `./data`, keeping owners and modes (`sudo tar -cpzf backup.tgz data`).
4. `docker compose up -d`.

To move one profile, use **Export** on its ⋯ menu instead. That gives an encrypted archive, and works while the rest keep running.

## If something's wrong

- **"can't reach Docker":** `DOCKER_GID` doesn't match the socket's group.
- **"browser containers run without an AppArmor profile"** in the log: BrowserPier's AppArmor profile isn't loaded. On Debian 13, start with `--profile apparmor` and check `docker compose logs apparmor`, or load it by hand: see [AppArmor](#apparmor).
- **`optional dependency "apparmor" didn't complete successfully`:** the `apparmor` service couldn't load the profile, and BrowserPier started without it; `docker compose logs apparmor` says why.
- **`--profile apparmor` fails with an error about `/etc/apparmor.d`** (rootless Docker or Podman, a host without AppArmor): leave the profile off there; see [AppArmor](#apparmor).
- **"the data dir … isn't on a volume or bind mount":** keep the `./data:/data` mount.
- **"browser network" … "Chromium couldn't get a network namespace of its own"** in the log at a session's start: the host can't give Chromium the network namespace it normally runs in (its kernel has no veth support, or the container engine refuses user namespaces inside a container), so this browser runs Chromium on its container's network. Pages still go out only through the browser's forwarder, with the same rules, and nothing else changes for them; but a compromised browser process could reach the container's network directly. The warning ends with the reason. On a stock Docker or Podman host it shouldn't appear: check that `modprobe veth` works on the host.
- **A page on your LAN or this server won't load:** pages can't reach private addresses, so a page can't get to your router, the server's other services or a VPS's metadata. To let one profile reach them, tick "Let pages reach the local network" in its settings. While the browser runs, its page's Activity panel lists the local addresses it was refused; the setting applies at the browser's next start.
- **Live view never connects:** port 7438 isn't open (UDP, and TCP for the fallback), or `BROWSERPIER_WEBRTC_IPS` isn't the address the viewer reaches. If it works elsewhere but not from one network, that network blocks it: set up [TURN](#turn-live-views-from-restrictive-networks).
- **TURN refuses a viewer with 486 (Allocation Quota Reached):** that viewer (a signed-in browser, or a handoff link) holds coturn's 40 relays. Each page load takes one per TURN URL and network interface, and a UDP relay a page didn't release counts until it times out, up to 10 minutes. Close extra live-view tabs and wait, or raise `user-quota` (and `total-quota`) in the compose file's turn service.
- **The turn service exits at once:** `BROWSERPIER_TURN_SECRET` is unset or shorter than 16 characters (`docker compose logs turn`).
- **"Pool overlaps with other one on this address space":** `10.247.74.0/24` is taken on this host. In `.env`, set `BROWSERPIER_NET` to other first three numbers (say `10.247.75`) and `BROWSERPIER_TRUSTED_PROXIES` to match (`10.247.75.3`).
- **"the browser container stopped, but Docker reported an error stopping it"** in the log, under rootless Podman on Ubuntu: AppArmor keeps Podman from stopping `pasta` when the last container stops. Browsers still stop and keep their logins; [CONTRIBUTING.md](../CONTRIBUTING.md#on-rootless-podman) has the one-line fix for the host.
- **"Two-step sign-in is in a broken state"** after the password, and "the two-step state is partial or can't be read" in the log: part of the two-step state is missing or damaged (a database edited or restored by hand, say), so every sign-in is refused rather than let through on the password alone. Reset it with `docker compose exec browserpier browserpier 2fa reset`, sign in with the password, then turn it on again.
- **Handoff link says it needs HTTPS:** the phone opened it over plain HTTP from outside your network. Use Caddy, or open it on Tailscale.
