# AGENTS.md: working on BrowserPier

- `SPEC.md` is the source of truth for behaviour, decisions, and scope; raise disagreements rather than silently diverging, and update it when a decision changes.
- Visual semantics: `design/DESIGN.md` and `design/screens/`. Docs: `site/STYLE.md` (update docs in the same PR as behaviour changes). Host/Podman notes: `CONTRIBUTING.md`. Releases: `RELEASING.md`.
- Track work in GitHub Issues on `Oni-giri/browser-pier` (`v1.1`, `later`, `optional`), close via `Fixes #<n>`, open new issues for follow-ups, and report unfixed security gaps only in private GitHub Security Advisories.
- Branches: `<n>-<slug>`. Commits: small, starting with `#<n>:`. Only the maintainer signs; commits, pull requests, and comments carry no AI credit trailers or lines.

## Non-negotiable invariants (not all enforceable on new code)

- **Visual mode CDP boundary:** no CDP client stays attached to the page; input goes through xdotool and the stream comes from X. The only narrow exception is a vault fill's read-only `fillcheck` during a human-approved fill (`SPEC.md` §3).
- **No fingerprint spoofing:** each profile keeps one real, stable browser.
- **Vault secrets:** never reach an agent, log, URL, command line, error, DB, export, or activity log; read per use, register via `sessions.Manager.RegisterSecret` before the first keystroke, and type via xdotool stdin or `Input.insertText`.
- **Credential approvals:** links are never link-only and grant no control until the person chooses "I'll do it myself".
- **Untrusted content & secrets at rest:** every new route/tool returning page-derived text goes through `internal/fence`. Hash tokens, PIN, and admin password at rest; webhook URL/secret and proxy passwords stay usable at rest and are never logged.

## Verification & Docker discipline

- Before calling a task done, run `make lint && make test && make build` (enforces container guard, redaction, design, env-doc, and docs-style invariants) and verify login persistence for real (start a browser, sign in to a test site, stop it, start it again, confirm the login survived).
- Docker tests (`-tags docker`) use ~300 MB/browser (multiplied by `-race`): check `free -m`, serialize across agents with `flock /tmp/docker-tests.lock`, cap RAM (`systemd-run --user --scope -p MemoryMax=6G`), keep stress probes bounded, and remove leftover `browserpier-*`/`bp-test-*` containers.
- Prefer the standard library and minimal dependencies. Keep Steel attribution in `NOTICE`; add user-facing notes to `CHANGELOG.md` at release time.
