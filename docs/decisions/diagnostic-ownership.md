# Can an agent own a document's timing history?

> Historical study. The decision below was superseded for dedicated test profiles. Owners can now enable DevTools on a profile and accept shared activity and detectable console reads. See [the current specification](../../SPEC.md).

**Decision, 16 December 2026. Keep timing diagnostics unavailable on shared persistent profiles.** A new foreground document can contain timing evidence caused by a person in another tab. The [earlier study](agent-diagnostics.md) showed which facts Chromium exposes. Its condition for using them safely remains unmet.

## What failed

A shared timing read would have to establish that one authorized token continuously owned the session, foreground tab, frame and document from creation through delivery. It would also have to exclude activity inherited from another operator. A lease checks access and serializes page calls. Its generation invalidates stale references after a person takes over. Neither fact establishes who caused each browser entry.

The shipped Chromium image reproduced the following sequence separately for an unlocked handoff link and live-view Take control. The fixture uses the real session manager, handoff service and OS input on the browser display. It exercises those transitions directly without a human operating the UI.

1. An agent opened a local page. Both agent tokens were denied page reads while a person controlled the browser.
2. One human click caused an immediate 404. The page verified the status in Resource Timing, then waited on a server barrier. No debugger was attached during the person's turn.
3. After handback, the first agent connected through authenticated raw CDP while a second authorized token read the page. That client disconnected. The second token opened a fresh same-origin foreground document with a storage listener.
4. Only then did the server release the original request. The background page observed its delayed 404 and wrote a storage key. The fresh tab reacted by fetching another missing resource. Its own timing list showed a 404 and the fixture acknowledged it to the server.

The third request starts after the new document exists. It belongs to the correct tab, frame, loader and time window. Its cause still crosses the handback. The server barrier makes this independent of any proposed grace period. Chromium supplies no token or human-turn identifier for the causal chain. A count, duration or status alone would disclose that an event happened.

A separate test held a valid page lease while another authorized CDP client navigated the document and opened a new foreground tab. The lease remained live through both changes. Checking the tab and loader again can catch a change but cannot disprove the storage example, where neither needs to change during a read.

## Would a milestones-only report be safe?

The second token also navigated to identical local HTML before and after the person's turn. On the first visit there was no blocking script. On the second visit the inherited storage key caused the parser to wait for a script served with a 200 ms delay. Both handoff and takeover runs verified that the script executed, its duration was at least 180 ms, and its response ended by the start of DOMContentLoaded (1 ms rounding tolerance). The fixture checked the order of first response, DOMContentLoaded and load, then signaled the result to the test server without sending timing values to an agent.

This is a counterexample to treating document milestones as independent of another operator simply because we omit resource names. It does not estimate an exact latency difference, identify an operator from a duration or establish that every page has this dependency. The test scripts belong to the synthetic site. BrowserPier injected no instrumentation.

## Original recommendation before profile opt-in

| Entry point | Decision |
| --- | --- |
| New tab, navigation, reload or redirect | Refuse history. A new loader can receive old work. A same-document change can also retain existing entries. |
| Handoff, takeover, hold, competing token, raw client, inactive tab or uncertain frame | Refuse history before reading. Releasing a lease or dropping an in-memory list cannot establish provenance. |
| Restored tab, restart or reconnect | No trust carries over. Storage and worker registrations can outlive a session. No worker-specific attribution was tested or assumed. |
| Network outcomes and performance | No agent timing read, even for the navigation entry alone. Milestones can depend on shared state. Zero status is ambiguous, missing resources need not be absent, and the timing buffer is incomplete. |
| Diagnosis and console | No timing summary or console fallback. No automatic replay, extra navigation, hooks or domain subscriptions. |
| Current element inspection | Remains available in API mode. It reads current geometry and control state without taking a timing history. |

## Profile opt-in

The owner can accept mixed activity on a dedicated test profile. The four summaries are now available there. The handback marker warns about delayed work and the time filter drops older entries. Neither establishes who caused a request. Without opt-in, a diagnostic read in API mode returns 403 before contacting the browser. The existing CDP endpoint and ordinary page tools keep their own access rules.

## Reproduce

From the repository root with the same rootless Podman setup as the earlier study, check memory and use the pinned image. The test site serves only synthetic pages. Its scripts check the three statuses locally and send completion signals. No real account is needed.

```sh
free -m
flock /tmp/docker-tests.lock systemd-run --user --scope -q -p MemoryMax=6G -- \
  env DOCKER_HOST="unix://$XDG_RUNTIME_DIR/podman/podman.sock" \
  BROWSERPIER_TEST_IMAGE=ghcr.io/oni-giri/browser-pier-chromium@sha256:337ca1d9bcf4881ec6a0e8a7415a9aaa6cb8d3cd437ed94d313559330a56c265 \
  BROWSERPIER_USERNS_MODE=keep-id BROWSERPIER_TEST_SITE_HOST=host.docker.internal \
  go test -race -count=1 -tags docker -timeout 20m -v -p 1 \
  -run '^(TestProfileDevTools|TestDiagnosticOutcomes|TestMCPDevTools|TestTimingOwnership|TestPageLeaseDoesNotPinDocument|TestRestoredTabsAfterAStop|TestLoginSurvivesStopAndStart)$' \
  ./internal/api ./internal/sessions ./internal/mcp

go test -race -p 2 ./internal/api ./internal/mcp ./internal/sessions
```

Both ownership cases, the concurrent-client case, restored tabs and login persistence passed on the pinned image. The restart tests independently verify persistence. The ownership fixture checks for private markers in normal page output, activity and orchestrator logs. The tests also check that the tools refuse reads during human control, omit the immediate 404 after handback and warn both agents about delayed activity. Separate route tests cover disabled profiles, Visual mode and revoked tokens.
