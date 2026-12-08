# Browser image

`ghcr.io/oni-giri/browser-pier-chromium`: headful Chromium on Xvfb with a minimal desktop (JWM and a taskbar, `jwmrc`), xdotool for OS-level input, GStreamer sidecars that stream the display as H.264, live and, for session recordings, as fragmented MP4, a locked-down PulseAudio null sink so every browser has virtual sound output, and a private session bus (Debian's `dbus-daemon`) on which the entrypoint answers Chromium's file choosers as a desktop portal would (`entrypoint/portal.go`, with `github.com/godbus/dbus/v5`, BSD-2-Clause; see `NOTICE`), so no file dialog shows: an agent or the person in control answers each chooser from the profile's uploads. A browser whose bus or portal can't start exits rather than fall back to Chromium's own dialog (PROJ-183). In Visual mode Chromium's accessibility goes over the same bus, and the entrypoint reads the page's element tree from it (PROJ-150). No `xdg-desktop-portal` or other portal is installed; the build fails if one is. See SPEC.md §3 for why it's built this way.

```sh
make image-chromium   # build from the repo root
make test-docker      # build, then run the tests that need Docker against it
```

## Running it

The orchestrator starts these containers; nothing else should. Each one needs:

| What | How | Why |
|---|---|---|
| Seccomp profile | `--security-opt seccomp=seccomp.json` (embedded as `chromium.SeccompProfile`) | Chromium's sandbox needs user namespaces, which Docker's default profile blocks. Without it Chromium won't start. |
| AppArmor profile | Docker's, or `--security-opt apparmor=browserpier` where Docker's refuses user namespaces (AppArmor 4, Debian 13, with Docker 29.1 or earlier) | `apparmor/browserpier` is Docker's profile plus `userns`. The image carries it, and `apparmor/load`, at `/usr/share/browserpier/apparmor/`, for the compose file's loader service; the Umbrel app's `hooks/pre-start` carries copies, written by `go generate -run gen_umbrel_hook ./images/chromium`. The orchestrator picks the profile by running the image with the argument `sandbox-check`, which tests the namespaces and the chroot Chromium's sandbox needs, nested in Chromium's own network namespace as the browser runs it (or on its own, saying so, where that namespace can't be made), and exits 0 if they work; the image label `io.browserpier.sandbox-check=1` says the image has it. See "AppArmor" in `deploy/README.md`. |
| Capabilities | `--cap-drop ALL --cap-add SYS_CHROOT`, `--security-opt no-new-privileges` | The browser runs as a non-root user with no effective capabilities. The sandbox chroots inside its own user namespace, which needs `SYS_CHROOT` in the bounding set; without it the zygote dies at startup. |
| User | `--user UID:GID` (any non-root uid) | The orchestrator runs it as its own uid so it owns the profile files. `HOME` is `/tmp/home`, created at startup. |
| Profile folder | mounted at `/profile` | Chromium's user data dir, writable by that user. |
| Control socket dir | mounted at `/run/browserpier`, shared only with the orchestrator | The entrypoint creates `control.sock` there. |
| Files folder | mounted at `/files`, with `downloads/` and `uploads/` in it | A managed policy sends every download to `/files/downloads` without asking; the orchestrator puts uploads in `/files/uploads`. |
| Stop timeout | `docker stop -t 30` (or `StopTimeout` in the API) | The entrypoint closes Chromium on SIGTERM. Docker's default of 10 s is too short to rely on. |
| Shared memory | `--shm-size=1g` | Under 512 MiB the entrypoint falls back to `--disable-dev-shm-usage`, which is slower. |
| No published ports | — | Everything goes through the control socket. |

Settings, all optional:

| Variable | Default | |
|---|---|---|
| `BROWSERPIER_SCREEN` | `1920x1080` | Display size. The window fills it but for the 32-pixel taskbar along the bottom. |
| `BROWSERPIER_STOP_TIMEOUT` | `20s` | How long Chromium gets to close before it's killed (in addition to up to 3 s to trim excess tabs and 5 s for `Browser.close` itself, within the container's 30 s stop timeout). Keep it under the container's stop timeout. The orchestrator doesn't set it, and its create guard refuses it; a test that changes it does so in a test image's own `ENV`. |
| `BROWSERPIER_PROFILE_DIR` | `/profile` | |
| `BROWSERPIER_CONTROL_SOCKET` | `/run/browserpier/control.sock` | |
| `BROWSERPIER_PROXY_FILE` | `/run/browserpier/proxy.json` | `{"url": "socks5://user:pass@host:port"}` (or `http`, `https`): the profile's proxy. Read and deleted before Chromium starts. |
| `BROWSERPIER_GEOIP_URL` | none | Endpoint to look up the exit location (`country_iso`, `time_zone`); empty for no lookup. It follows a redirect only on its own host (http → https on the same port or on 443 allowed, never back), three at most, at a start and in the proxy check alike. |
| `BROWSERPIER_GEO_COUNTRY`, `BROWSERPIER_GEO_TZ` | none | The location the profile ran with last time; the zone is kept while the country is the same. |
| `BROWSERPIER_TZ_OVERRIDE`, `BROWSERPIER_LOCALE_OVERRIDE` | none | The profile's manual time zone and language; they win. |
| `BROWSERPIER_MODE` | `api` | `visual` adds `--force-renderer-accessibility=basic`, points Chromium's accessibility at the session bus (`AT_SPI_BUS_ADDRESS`, `ACCESSIBILITY_ENABLED=1`; the bus is the one the file chooser portal is on, in every mode) and serves `/tree` (PROJ-150). `api` changes nothing. |
| `BROWSERPIER_CHOOSER_TIMEOUT` | `5m` | How long a page's file chooser waits for an answer before it is cancelled (1 s to 1 h). The orchestrator doesn't set it, and its create guard refuses it; tests shorten it in a test image's own `ENV`. |
| `BROWSERPIER_MOUNT_CHECK` | none | When set, both `/profile` and the control socket's folder must hold a `.browserpier-mount` file with this value, or the entrypoint exits 1 before touching the profile. The orchestrator sets it so a wrong host path can't open an empty profile. |

## Chromium's network namespace

Chromium runs in a user and network namespace of its own, which the entrypoint makes through a helper (`netns-exec`, the entrypoint's own binary) as it starts it: the browser's uid and gid map to themselves, loopback and a veth pair with both ends inside are up, with `192.168.1.100/24` and no route out, and the helper has dropped every capability before Chromium starts (`entrypoint/netns.go`). Chromium sees a network that is up, so it reports itself online, and only the forwarder's listener, passed in from outside, leads anywhere: a compromised browser process can't reach the container's network, the Docker host or a cloud metadata address, nor borrow the network of a process outside. Chromium's own sandbox nests inside. `docker run … <image> netns-check`, under the confinement above, builds the namespace and runs a probe in Chromium's place that tries to get out, and says what it tried.

It needs no setting and nothing more from the container than the table above. Where the namespace can't be made (a kernel without veth, an engine that refuses nested user namespaces), the entrypoint logs one warning saying why, starts Chromium on the container's network as before, behind the same forwarder, and says so on `GET /network`; the orchestrator logs that warning as the session starts.

The container exits 0 only after a graceful stop: Chromium closed through CDP's `Browser.close` in time, so the profile is safely on disk. It exits 1 if Chromium crashed, failed to start, had to be killed, or had to be stopped with SIGTERM because CDP didn't answer (which can lose the last few seconds of cookie writes); the last log line says which.

## Proxy check

With the argument `proxy-check`, the entrypoint tests a proxy instead of starting the browser, for the admin's Test button (SPEC.md §3). The image label `io.browserpier.proxy-check=1` says it can; with an older image the orchestrator says to update it. The orchestrator runs it with a browser's settings and network, less the profile, files, shared memory and `SYS_CHROOT`, with `/run/browserpier` the only mount, 128 MiB and 64 processes. It reads and deletes `proxy.json` (`BROWSERPIER_PROXY_FILE`) as a start does, builds the forwarder for that proxy and looks up the exit through it at `BROWSERPIER_GEOIP_URL`, with a start's 5 s lookup timeout, which bounds the whole check. No Xvfb, no Chromium, no control socket, no mount check. It logs nothing, and prints one JSON line on standard output, then exits 0 if the proxy works and 1 if not:

```json
{"ok":true,"ip":"198.51.100.23","country":"DE","time_zone":"Europe/Berlin","locale":"de-DE","accept_languages":["de-DE","de","en-US","en"],"ms":312}
{"ok":false,"reason":"auth"}
```

`reason` is one of `unreachable` (the name doesn't resolve, or nothing answers), `tls_proxy` (the TLS handshake with an `https` proxy failed), `auth` (407, or SOCKS5 refused the method or the credentials), `refused` (the proxy answered but opened no tunnel), `timeout` (the time ran out before the tunnel opened), `lookup` (the tunnel opened, but the endpoint gave no usable answer, or none in time), `lookup_off` (`BROWSERPIER_GEOIP_URL` is empty; nothing is contacted) or `failed` (no usable proxy file). It never holds the proxy's or the endpoint's own words.

## Control socket

HTTP over the Unix socket:

| Path | |
|---|---|
| `GET /healthz` | `ok` once Chromium answers on CDP. The socket only appears once it does. |
| `/cdp/...` | CDP over HTTP and WebSocket, relayed to Chromium's loopback port (`/cdp/json/version`, `/cdp/devtools/browser/...`). URLs in CDP's JSON still say `ws://127.0.0.1:9222`; rewrite them. |
| `GET /screenshot` | The display as PNG; `?width=` scales it down. `X-Screen-Width` and `X-Screen-Height` give the screen size. |
| `GET /grid` | A region of the display (`?x=&y=&w=&h=`, all or none, cut off at its edges; without one, all but the taskbar) as 160×100 bytes, row by row: the average brightness of the part each covers, never pixels. For agents' screen watches (PROJ-214), in both modes. It is read with core X11's `GetImage`, in pure Go, in strips of at most 1 MiB into one buffer; every length is checked, and any display but 24-bit colour in 32-bit little-endian pixels is refused. One grab at a time, 3 s at most. 400 for a region that is off the screen. |
| `POST /input/click` | `{"x", "y", "button", "double"}` in screen pixels, through xdotool. |
| `POST /input/type` | `{"text"}`, up to 2000 characters, through xdotool; `\n` presses Enter. |
| `POST /input/live-type` | `{"text"}`, as `/input/type` at instant pace, for the live view's Type button: the person's input, so it doesn't wait for an agent's shortcut gap. |
| `POST /input/events` | The live view's mouse and keyboard: a JSON array of `{"t": "move", "x", "y"}`, `{"t": "down"/"up", "b": 1-3}`, `{"t": "wheel", "dx", "dy"}`, `{"t": "keydown"/"keyup", "k": "<X keysym>"}`, fed to one long-running `xdotool`. |
| `POST /input/release` | Lets go of any key or button the live view still holds. |
| `GET /tree` | Visual mode only: the active tab's page from the session bus (Chromium's accessibility), as JSON (document URL, title and box; each node's AT-SPI path, parent, depth, role and state numbers, name, a field's text, boxes in screen pixels, a few attributes; a password field's `filled`, never its text). `?nodes=`, `?depth=`, `?string=` and `?ms=` lower the limits (20,000 nodes, depth 128, 1,000 bytes, 2 s); a read cut short says why in `cut`. 404 when no page is showing, 504 when nothing was read in time, 502 when the bus fails. One read at a time. Read-only: see `readMethods` in `entrypoint/tree.go`. With `?verify=1`, which only text watches send, each element but text has its CSS `display`, names go up to 64 KB (4 MB together for the long ones) and say if they are cut (`name_cut`), and `whole` is true when nothing was cut off by a limit or left waiting, everything still there could be read, and the same document was still in front at the end. What went as it was read (defunct, unknown to the bus, or a null child) is gone and doesn't count; any other error does. Only such a read, with no name cut, can show that a text isn't in the tree, which re-arms a watch for a text that appears. It can't show that the text isn't on the screen (`ANTI-BOT.md`, Watches), nor that nothing changed meanwhile. |
| `GET /tree/node` | Visual mode only: `?app=&doc=&id=`, one element read again for a click by ref: its role, states, name and box now, `stale` if it or its document is gone, and what Chromium's hit test finds at its centre when it isn't the element. |
| `GET /geo` | The location the browser runs with: country, time zone, locale, Accept-Language list, and where they came from. |
| `GET /network` | `{"own_namespace": true}` when Chromium is in its own network namespace, or `{"own_namespace": false, "warning": "…"}` saying why it isn't. |
| `GET /proxy/stats` | Bytes sent and received through the proxy, when there is one. |
| `GET /chooser` | The page's open file choosers: `{"choosers": [{"id": "c3", "multiple": false, "accept": ["*.pdf"], "age_ms": 1200}]}`. 503, saying why, when the portal is off or couldn't start. |
| `POST /chooser/{id}` | `{"files": ["name", …]}` (bare names in `/files/uploads`, each checked with `lstat`; at most 10, one unless `multiple`) or `{"cancel": true}`: 204, or 404 for an id that isn't open, 400 for a bad name, 422 for a missing file or too many. |
| `GET /stream` | The display as an H.264 Annex-B byte stream (constrained baseline, 30 fps, keyframe every 2 s), one reader at a time (409 otherwise). The encoder runs only while it's read. |
| `GET /record` | The display as fragmented MP4 to keep (PROJ-23): at most 5 fps, 3/4 of the screen, H.264 High at constant quality, one keyframe at the start, a fragment about every frame. A pipeline of its own, one reader at a time (409 otherwise), run only while it's read; the live stream is unchanged. |

## Sound output

Every browser runs an always-on locked-down `pulseaudio` daemon with a single virtual null sink (`module-null-sink`, `sink_name=browserpier_sink`, 48 kHz stereo `s16le`, `Built-in Audio Analog Stereo`, without `module-suspend-on-idle`), in both modes and with no profile switch.

- **Slim packaging (`browserpier-no-alsa-plugins`):** an empty stand-in package (`Provides: libasound2-plugins`, matching `browserpier-no-terminal`) is installed ahead of `pulseaudio` (and before `libnss-unknown`, because `pulseaudio`'s `postinst` runs `adduser --system pulse`) so `libasound2-plugins` and `libavcodec61` aren't pulled in — neither Chromium (`libpulse0`) nor GStreamer's `pulsesrc` uses them. Build-time checks also require GStreamer's `pulsesrc`, `opusenc`, `oggmux`, `audioconvert`, and `audioresample` elements (already in `gstreamer1.0-plugins-good`/`base`).
- **Socket and confinement (`/tmp/browserpier-pulse-<uid>`):** `pulseaudio` listens only on a container-private Unix path socket at `/tmp/browserpier-pulse-<uid>/native` inside a `0700` directory owned by the browser's uid (outside `/run/browserpier`, `/files`, and `/profile`), using `module-native-protocol-unix` with peer-credential authentication (`auth-anonymous=0`, `auth-cookie-enabled=0`, `SO_PEERCRED`), `enable-memfd = yes` (no `/dev/shm` files), `--disallow-module-loading`, and `autospawn = no` in both `/etc/pulse/client.conf` and the per-session client config. No TCP/UDP or abstract socket, no host `/dev/snd`, and `DISPLAY`, `DBUS_SESSION_BUS_ADDRESS`, `DBUS_SYSTEM_BUS_ADDRESS`, and `XDG_RUNTIME_DIR` are stripped from `pulseaudio`'s environment. `PULSE_SERVER` and `PULSE_CLIENTCONFIG` are passed only to Chromium.
- **Audio service sandbox (`--enable-features=AudioServiceSandbox`):** Chromium runs with `--enable-features=AudioServiceSandbox` (`kAudioServiceSandbox` checked in the Chromium binary at image build time), moving `audio.mojom.AudioService` from `--service-sandbox-type=none` (`CapEff: CAP_SYS_CHROOT`, `Seccomp_filters: 1`) into Chromium's Linux audio seccomp-BPF sandbox (`--service-sandbox-type=audio`, `CapEff: 0`, `Seccomp_filters: 2`) with no changes to `seccomp.json`, `apparmor/browserpier`, capabilities, or container guards.
- **Lifecycle:** container startup fails closed if PulseAudio cannot bind `<dir>/native`. On an unexpected runtime exit, Chromium and logins stay alive while the entrypoint restarts PulseAudio with bounded backoff (at most 3 restarts per session) and terminates Chromium's stale `audio.mojom.AudioService` descendant via `pidfd_open` + `pidfd_send_signal` (verified by exact whole-token argv `--type=utility` and `--utility-sub-type=audio.mojom.AudioService` across NUL/space delimiters, descendant lineage under `browserPid` since Chromium forks the sandboxed service from its non-suid zygote, and matching `/proc/<pid>/ns/pid` to exclude nested-namespace renderers) so Chromium respawns a fresh sandboxed audio service. On graceful shutdown, the supervisor stops before `Browser.close` and PulseAudio stops after `Browser.close` finishes.

## Seccomp profile

`seccomp.json` is Docker's default profile with `clone` and `unshare` allowed. Regenerate it with `go generate ./images/chromium` after bumping the pinned commit in `gen_seccomp.go`.
