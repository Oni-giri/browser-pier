# What an agent can learn after a failed click

> Historical study. The decision below was superseded for dedicated test profiles. Owners can now enable DevTools on a profile and accept shared activity and detectable console reads. See [the current specification](../../SPEC.md).

**Follow-up.** The [ownership test](diagnostic-ownership.md) found that a fresh tab can inherit work from a previous operator. Timing diagnostics remain unavailable.

**Recommendation for maintainer review, 16 December 2026.** Keep event capture off. Pursue a small timing read only where BrowserPier can establish who controlled the document. No production code, permissions or Visual mode behavior changes here.

A synthetic Download button sent one POST, received HTTP 500 and left the rendered text unchanged. Even without an event observer, an isolated-world read found the 500. It could not prove which click triggered it or recover the method. An agent should report the evidence and avoid repeating a submission whose outcome is uncertain.

## Decision by source

| Source | Recommendation | Reason |
| --- | --- | --- |
| Rendered text | Keep existing tools | Useful for visible errors. The test page showed none. |
| Resource and Navigation Timing | Limited go for an isolated, agent-owned document | Existing short-lived reads can report completed same-origin statuses and durations. History survives a change of operator. |
| Main-thread console and exceptions via Runtime | No-go | A page-visible side effect appeared on the shipped browser. Reconnecting also replayed older messages. |
| Browser errors via Log | No-go for agent capture | Even a fresh listener accepted a delayed failure from a person's turn. Messages can include sensitive URLs and arbitrary worker text. |
| Network events | No-go | No retrospective coverage in this run. Live events include sensitive metadata and add traffic. No evidence of safe attribution across ownership changes. |
| Main-world hooks | Reject without testing | Wrapping page functions would change the page and violate the isolated-world rule. |
| Forwarder refusals | Keep admin-only | Changing access would require a separate decision under SPEC §3. |

## The handback test changes the decision

The test used OS input via the control socket to simulate a person's turn. It exercised browser history and event delivery. It did not run the product's handoff or revocation workflow.

1. **Old messages replay.** After a simulated turn, enabling Runtime, Log and Network returned 24 earlier facts including a human console message, exception and failed request. In this sample all arrived before the relevant enable reply and carried timestamps before arming. Either filter removed them. The 1,500-message test replayed the last 1,000 main-thread messages. This measures Runtime only.
2. **Live events mix causes.** The agent's delayed work ran during the simulated person's turn. In the reverse direction, a person's click scheduled a timer for 1.5 seconds later. The test armed Log alone after the click. The immediate 404 failed the filters. The delayed 404 passed both, even though the agent had done nothing. Section 7 of the [run](agent-diagnostics-run.txt) records both results.
3. **Timing survives too.** The document's resource list contained both human requests. Dropping locally buffered data or advancing a cursor cannot remove the delayed callback. Filtering by time, URL or the order of CDP replies cannot establish ownership. Wall clocks can move and replay ordering is an observation, not a protocol guarantee.

Consequently, suppress the entire result when ownership is uncertain. Before shipping any timing read, require evidence of uninterrupted exclusive control by the same authorized token from document creation through response delivery. Treat restored documents, previous human or other-client access, ambiguous frames, background work and ownership gaps as unsupported unless isolation can be demonstrated. A new lease alone is insufficient. Verify against real handoff, revocation, navigation and concurrent clients first. Never refresh or retry to manufacture a clean interval.

## Coverage of the failed action

The [harness](../../internal/cdp/diag_spike_docker_test.go) reads rendered body text as a proxy for visible feedback. It does not invoke the full snapshot tool. Section 1 compares that text, isolated-world timing and one observer with three enabled domains on the **same click**. Domain columns identify the event source within that joint experiment. Section 7 repeats the fixture independently with timing alone. Each trial checks for exactly one order POST.

| Fixture event | Timing after 2.5 s | Log | Network | Runtime |
| --- | --- | --- | --- | --- |
| Main-thread warning | None | None | None | Warning |
| Order POST returns 500 | 500, duration, no method | Failure text | POST and 500 | Page's own error |
| Closed port | Status 0 | Transport error | Failed load | Page's own error |
| Cross-origin fetch blocked by CORS | Status 0 | CORS and failure text | CORS reason | Page's own error |
| Two cross-origin 404 images | Both status 0, transfer size exposed only with Timing-Allow-Origin | Two failures | Two 404s | None |
| Same-origin 302 to 404 | Redirect flag and final status | Final failure | Both hops | Page's own error |
| Cached fetch and reused image | Cached 200 for fetch, no separate image entry | None | Cached response for fetch | None |
| Rejected promise and delayed exception | None | None | None | Both exceptions |
| Delayed fetch at 1.5 s | 404 | Failure text | 404 | Page's own error |

The earliest read varied with scheduling. At about 300 ms the delayed fetch was absent. The later read had eight resources from the click. The server saw the CORS request and no additional cached-image GET. A zero status cannot distinguish blocking, transport failure or hidden cross-origin detail. The closed-port error reflected the forwarder. This test cannot classify all proxy failures.

A second observer started 2.5 seconds after the click saw stored Log and Runtime events and no earlier Network requests. Reload removed the click's entries in this fixture. A same-origin navigation through a redirect reported one redirect. With Log alone, a separate form submitted once, navigated to a 500 document and loaded a missing image. Log saw both failures and Navigation Timing exposed the 500. Cross-process navigation, embedded targets and restored history were not tested.

## Coexistence and resource costs

The test used a direct page-target socket through the control relay. Another client enabled and disabled Log, Runtime and Network, then disconnected. The first client continued to receive all three kinds of events. Section 3 compares ten accessibility-tree and text reads with the observer and ten without, in that order. This checks basic coexistence only.

The existing three-second page-behavior probe registered a signal with Runtime alone and with all three domains. It registered none with Log or Network alone. The positive control registered signals. A quiet probe cannot establish invisibility. Worker output alone generated substantial Log traffic in section 4.

Section 5 used two passes in opposite order on the same VM while other tests were running. Each pass navigated to a fresh document, warmed up with one burst, then waited three seconds after observer setup before sampling idle memory. Each of eight timed bursts made 300 fetches with 2 KiB responses and 300 console calls. The harness checks 2,400 fetches per pass.

| Workload and observer | Median ms per burst across 16 bursts | Received MB per eight-burst pass |
| --- | ---: | ---: |
| 200, no observer | 142 | — |
| 200, attached without domains | 147 | 0.0 |
| 200, Log | 151 | 0.0 |
| 200, Network | 186 | 8.5 |
| 200, Runtime | 153 | 2.1 |
| 200, all three | 176 | 10.6 |
| 500, no observer | 152 | — |
| 500, Log | 153 | 0.8 |

Bytes include replies and replay, rounded to 0.1 MB. Log received 301 events during setup and idle on the 500 workload and 2,400 more during each measured pass. It received no events during the timed successful bursts. The 1 ms difference on failures is too small to separate from noise. These samples do not establish a fixed cost.

Without an observer the successful workload used 277 and 300 MB idle, then 283 and 300 MB after the respective passes. With Network it used 283 and 297 MB idle, then 297 and 311 MB. These cgroup readings include cache. Summed renderer RSS in the trace can count shared pages multiple times. Neither metric isolates the observer's own allocation.

## Product scope and approval

SPEC §8 and the production CDP allow-list forbid enabling domains. **No exception is recommended.** Only the maintainer can approve a change. The narrowest candidate considered was explicit opt-in for one API-mode action with Log.enable and Log.disable on a dedicated connection. It would have required an exception for both the extra connection and enabling Log. The experiment read for two seconds after form navigation. A production wait inside the action lease could delay Take control. Cancellation must discard all evidence and close the connection. There is no proposed listener between calls. The failed isolation test rules this design out. A change to Runtime or Network access would require its own review.

For any future read, bound work and bytes before retaining data. Return only normalized counts, status classes and durations. Omit raw URLs, paths, headers, bodies, browser messages and identifiers. Scrub and fence any derived output. The synthetic trace includes fixture URLs for reproducibility. Never collect comparable traces from signed-in pages.

- **Shared diagnostics** should establish ownership and availability before storing anything. Defer cross-call history.
- **Console** remains unsupported. Browser-generated resource errors cannot stand in for page exceptions.
- **Network and performance** can explore timing summaries under the isolation conditions above. Omit methods, pending requests, hop lists and definitive transport causes.
- **Diagnosis** should distinguish “No failed requests observed in the available entries” from “No capture was running”, “History unavailable after a change of control” and “Console unavailable”. Report gaps and avoid causal claims.

## Reproduction

The run used the shipped 0.9.0 image pinned below, Chromium 156.0.8078.129, protocol 1.3, on an Ubuntu VM with 10 vCPUs, 16 GB RAM and rootless Podman 5.7.0. The base checkout was fe26471. The fixture uses local HTTP listeners, a closed port, one API-mode browser and a synthetic profile with local network access. No external test site or credentials are needed. The test skips unless explicitly enabled.

With the Podman user socket running and a Docker-compatible CLI named `docker` on PATH, run from the repository root. Check available memory first. For Docker Engine use its socket and omit the Podman-specific host and user namespace overrides.

```sh
free -m
flock /tmp/docker-tests.lock systemd-run --user --scope -q -p MemoryMax=6G -- \
  env DOCKER_HOST="unix://$XDG_RUNTIME_DIR/podman/podman.sock" \
  BROWSERPIER_DIAG_SPIKE=1 BROWSERPIER_SPIKE_OUT="$PWD/diag-run.txt" \
  BROWSERPIER_TEST_IMAGE=ghcr.io/oni-giri/browser-pier-chromium@sha256:337ca1d9bcf4881ec6a0e8a7415a9aaa6cb8d3cd437ed94d313559330a56c265 \
  BROWSERPIER_USERNS_MODE=keep-id BROWSERPIER_TEST_SITE_HOST=host.docker.internal \
  go test -count=1 -tags docker -timeout 20m -run '^TestDiagnosticsSpike$' ./internal/cdp/
```

Compare the generated file with the recorded observations, especially sections 2 and 7. A passing test validates fixture checks including POST counts. It cannot certify privacy or declare a browser version safe.
