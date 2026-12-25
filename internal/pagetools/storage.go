package pagetools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/debugsanitize"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	defaultStorageLimit      = 30
	maxStorageLimit          = 100
	maxStoragePrefixBytes    = 128
	maxStorageScanKeys       = 500
	maxStorageRawValueBytes  = 16 << 10  // 16 KiB per raw value before scrubbing
	maxStorageTotalRawBytes  = 256 << 10 // 256 KiB total raw value bytes per area
	maxStorageSWRegs         = 32
	maxStorageOutputBytes    = 8000
	maxStorageKeyChars       = 120
	maxStorageScalarOutChars = 160
	maxStorageJSONOutBytes   = 512
	storageCallTimeout       = 8 * time.Second
)

// storageAllowList is the narrow capability list for read-only site storage
// inspection. Generic Call still rejects Network.getCookies,
// ServiceWorker.enable/disable and every Storage.* method.
var storageAllowList = cdp.WithStorage(toolsAllowList)

var allStorageAreas = []string{"local_storage", "session_storage", "cookies", "service_workers"}

// StorageIn is the input for browser_storage / POST|GET /api/sessions/{id}/storage.
// Origin/URL parameters are intentionally omitted: inspection is strictly bound
// to the active tab's current approved origin.
type StorageIn struct {
	// Areas selects a subset of local_storage, session_storage, cookies,
	// service_workers. Omitted inspects all four.
	Areas []string `json:"areas,omitempty"`
	// Prefix filters localStorage/sessionStorage keys and cookie names by exact prefix.
	Prefix string `json:"prefix,omitempty"`
	// Limit caps returned items per area (default 30, min 1, max 100).
	Limit *int `json:"limit,omitempty"`
}

func (in StorageIn) validate() ([]string, int, error) {
	areas := allStorageAreas
	if len(in.Areas) > 0 {
		seen := map[string]bool{}
		picked := make([]string, 0, len(in.Areas))
		for _, raw := range in.Areas {
			if !slices.Contains(allStorageAreas, raw) {
				return nil, 0, &Error{Status: http.StatusBadRequest, Msg: "areas: want local_storage, session_storage, cookies or service_workers"}
			}
			if seen[raw] {
				return nil, 0, &Error{Status: http.StatusBadRequest, Msg: "areas: duplicate area " + raw}
			}
			seen[raw] = true
			picked = append(picked, raw)
		}
		areas = picked
	}
	if len(in.Prefix) > maxStoragePrefixBytes {
		return nil, 0, &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("prefix: at most %d bytes", maxStoragePrefixBytes)}
	}
	if !utf8.ValidString(in.Prefix) {
		return nil, 0, &Error{Status: http.StatusBadRequest, Msg: "prefix: must be valid UTF-8"}
	}
	for _, r := range in.Prefix {
		if r < 0x20 || r == 0x7f {
			return nil, 0, &Error{Status: http.StatusBadRequest, Msg: "prefix: control characters are not allowed"}
		}
	}
	limit := defaultStorageLimit
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > maxStorageLimit {
			return nil, 0, &Error{Status: http.StatusBadRequest, Msg: fmt.Sprintf("limit: want 1 to %d", maxStorageLimit)}
		}
		limit = *in.Limit
	}
	return areas, limit, nil
}

// jsReadStorage reads localStorage, sessionStorage and partition-scoped
// navigator.serviceWorker metadata strictly read-only inside the isolated world.
// Values exceeding maxValueLen or maxTotalBytes are marked oversized without
// slicing so secrets are never truncated before scrubbing.
const jsReadStorage = `(async (opts) => {
  const readArea = (getter) => {
    let store;
    try {
      store = getter();
    } catch (e) {
      return { available: false, entries: [], total: 0, matched: 0, scanned: 0, truncated: false };
    }
    if (!store) {
      return { available: false, entries: [], total: 0, matched: 0, scanned: 0, truncated: false };
    }
    let total = 0;
    try {
      total = Number(store.length) || 0;
    } catch (e) {
      return { available: false, entries: [], total: 0, matched: 0, scanned: 0, truncated: false };
    }
    const scanN = Math.min(total, opts.maxScan);
    let truncated = total > opts.maxScan;
    const encoder = new TextEncoder();
    const keys = [];
    for (let i = 0; i < scanN; i++) {
      let k;
      try {
        k = store.key(i);
      } catch (e) {
        continue;
      }
      if (typeof k !== "string") continue;
      if (opts.prefix && !k.startsWith(opts.prefix)) continue;
      if (k.length > 1024 || encoder.encode(k).length > 1024) {
        truncated = true;
        continue;
      }
      keys.push(k);
    }
    keys.sort();
    const matched = keys.length;
    const take = Math.min(matched, opts.limit);
    if (matched > take) truncated = true;
    const entries = [];
    let totalBytes = 0;
    for (let i = 0; i < take; i++) {
      const k = keys[i];
      let v = null;
      try {
        v = store.getItem(k);
      } catch (e) {
        entries.push({ key: k, unavailable: true });
        continue;
      }
      if (typeof v !== "string") {
        entries.push({ key: k, unavailable: true });
        continue;
      }
      // Avoid allocating another copy of a value already known to be too large.
      const rawLen = v.length > opts.maxValueLen ? v.length : encoder.encode(v).length;
      if (rawLen > opts.maxValueLen || totalBytes + rawLen > opts.maxTotalBytes) {
        entries.push({ key: k, oversized: true });
        truncated = true;
        continue;
      }
      totalBytes += rawLen;
      entries.push({ key: k, value: v });
    }
    return { available: true, entries, total, matched, scanned: scanN, truncated };
  };
  const out = {
    origin: typeof location === "object" && location && typeof location.origin === "string" ? location.origin : "",
    selfOrigin: typeof self === "object" && self && typeof self.origin === "string" ? self.origin : "",
    href: typeof location === "object" && location && typeof location.href === "string" ? location.href : "",
    secureContext: Boolean(globalThis.isSecureContext),
  };
  if (opts.local) out.local = readArea(() => globalThis.localStorage);
  if (opts.session) out.session = readArea(() => globalThis.sessionStorage);
  if (opts.sw) {
    out.swSupported = Boolean(typeof navigator === "object" && navigator && navigator.serviceWorker);
    if (out.swSupported && typeof navigator.serviceWorker.getRegistrations === "function") {
      try {
        const ctrl = navigator.serviceWorker.controller;
        if (ctrl && typeof ctrl.scriptURL === "string") {
          out.swController = { scriptURL: ctrl.scriptURL, state: typeof ctrl.state === "string" ? ctrl.state : "" };
        }
        const regs = await Promise.race([
          navigator.serviceWorker.getRegistrations(),
          new Promise((_, rej) => setTimeout(() => rej(new Error("timeout")), 1000)),
        ]);
        out.swChecked = true;
        const mapWorker = (w) => w && typeof w.scriptURL === "string"
          ? { scriptURL: w.scriptURL, state: typeof w.state === "string" ? w.state : "" }
          : null;
        out.swRegs = Array.isArray(regs)
          ? regs.slice(0, opts.maxSW).map((r) => ({
              scope: typeof r.scope === "string" ? r.scope : "",
              updateViaCache: typeof r.updateViaCache === "string" ? r.updateViaCache : "",
              active: mapWorker(r.active),
              waiting: mapWorker(r.waiting),
              installing: mapWorker(r.installing),
            }))
          : [];
        out.swTruncated = Array.isArray(regs) && regs.length > opts.maxSW;
      } catch (e) {
        out.swChecked = false;
      }
    }
  }
  return out;
})`

type jsStorageOpts struct {
	Local         bool   `json:"local"`
	Session       bool   `json:"session"`
	SW            bool   `json:"sw"`
	Prefix        string `json:"prefix"`
	Limit         int    `json:"limit"`
	MaxScan       int    `json:"maxScan"`
	MaxValueLen   int    `json:"maxValueLen"`
	MaxTotalBytes int    `json:"maxTotalBytes"`
	MaxSW         int    `json:"maxSW"`
}

type jsStorageEntry struct {
	Key         string `json:"key"`
	Value       string `json:"value"`
	Oversized   bool   `json:"oversized"`
	Unavailable bool   `json:"unavailable"`
}

type jsStorageArea struct {
	Available bool             `json:"available"`
	Entries   []jsStorageEntry `json:"entries"`
	Total     int              `json:"total"`
	Matched   int              `json:"matched"`
	Scanned   int              `json:"scanned"`
	Truncated bool             `json:"truncated"`
}

type jsSWWorker struct {
	ScriptURL string `json:"scriptURL"`
	State     string `json:"state"`
}

type jsSWReg struct {
	Scope          string      `json:"scope"`
	UpdateViaCache string      `json:"updateViaCache"`
	Active         *jsSWWorker `json:"active"`
	Waiting        *jsSWWorker `json:"waiting"`
	Installing     *jsSWWorker `json:"installing"`
}

type jsStorageSnapshot struct {
	Origin        string         `json:"origin"`
	SelfOrigin    string         `json:"selfOrigin"`
	Href          string         `json:"href"`
	SecureContext bool           `json:"secureContext"`
	Local         *jsStorageArea `json:"local"`
	Session       *jsStorageArea `json:"session"`
	SWSupported   bool           `json:"swSupported"`
	SWChecked     bool           `json:"swChecked"`
	SWController  *jsSWWorker    `json:"swController"`
	SWRegs        []jsSWReg      `json:"swRegs"`
	SWTruncated   bool           `json:"swTruncated"`
}

// Storage inspects read-only localStorage, sessionStorage, cookie metadata
// (never values), and service worker lifecycle/scope for the active tab's
// current approved debugging origin.
func (t *Tools) Storage(ctx context.Context, s sessions.Session, who Caller, in StorageIn) (string, error) {
	areas, limit, err := in.validate()
	if err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	prof, ok := t.devToolsProfile(ctx, s.Profile)
	if !ok {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	policy := prof.DevToolsOriginPolicy()
	if policy.MetadataOnly() {
		return "", &Error{Status: http.StatusForbidden, Msg: "Site storage inspection requires at least one approved debugging origin on this profile."}
	}

	wantLocal := slices.Contains(areas, "local_storage")
	wantSession := slices.Contains(areas, "session_storage")
	wantCookies := slices.Contains(areas, "cookies")
	wantSW := slices.Contains(areas, "service_workers")

	ctx, cancel := context.WithTimeout(ctx, storageCallTimeout)
	defer cancel()

	return runWith(ctx, t, s, who, storageAllowList, func(c *call) (string, error) {
		lctx := c.lease.Ctx
		navErr := &Error{Status: http.StatusConflict, Msg: "Site storage inspection aborted because the active document navigated or changed origin."}
		blockedErr := &Error{Status: http.StatusForbidden, Msg: "Site storage inspection is blocked for the current origin. Add it to the profile's approved debugging origins."}

		if err := c.refresh(lctx); err != nil {
			if errors.Is(err, cdp.ErrWorldGone) {
				return "", navErr
			}
			return "", err
		}
		top, err := c.topFrame(lctx, c.tgt)
		if err != nil {
			return "", err
		}
		if top.ID == "" || top.ID != c.frame || top.LoaderID == "" || top.LoaderID != c.loader {
			return "", navErr
		}
		approvedOrigin, ok := verifiedFrameOrigin(top)
		if !ok {
			return "", blockedErr
		}
		if !policy.AllowsOrigin(approvedOrigin) {
			return "", blockedErr
		}

		optsRaw, err := json.Marshal(jsStorageOpts{
			Local:         wantLocal,
			Session:       wantSession,
			SW:            wantSW,
			Prefix:        in.Prefix,
			Limit:         limit,
			MaxScan:       maxStorageScanKeys,
			MaxValueLen:   maxStorageRawValueBytes,
			MaxTotalBytes: maxStorageTotalRawBytes,
			MaxSW:         maxStorageSWRegs,
		})
		if err != nil {
			return "", err
		}
		var snap jsStorageSnapshot
		evalCtx, evalCancel := context.WithTimeout(lctx, t.quick)
		err = c.tgt.Eval(evalCtx, c.world, fmt.Sprintf("%s(%s)", jsReadStorage, optsRaw), &snap)
		evalCancel()
		if err != nil {
			if errors.Is(err, cdp.ErrWorldGone) {
				return "", navErr
			}
			return "", c.timedOut(lctx, err)
		}
		if !verifiedEvalOrigin(snap, approvedOrigin) {
			return "", navErr
		}

		var cookieRes cdp.CookieMetadataResult
		var cookieErr error
		if wantCookies {
			cookieURL := cookieQueryURL(approvedOrigin, snap.Href)
			cctx, ccancel := context.WithTimeout(lctx, t.quick)
			cookieRes, cookieErr = c.tgt.CookieMetadata(cctx, []string{cookieURL})
			ccancel()
			if cookieErr != nil && (lctx.Err() != nil || errors.Is(cookieErr, cdp.ErrClosed)) {
				return "", cookieErr
			}
		}

		var cdpSW cdp.ServiceWorkerSnapshot
		if wantSW {
			swCtx, swCancel := context.WithTimeout(lctx, t.quick)
			swSnap, swErr := c.tgt.ServiceWorkers(swCtx, approvedOrigin)
			swCancel()
			if swErr != nil && (lctx.Err() != nil || errors.Is(swErr, cdp.ErrClosed)) {
				return "", swErr
			}
			if swErr == nil {
				cdpSW = swSnap
			}
		}

		// Post-read race and policy verification: discard all collected data
		// if visibility, frame, loader, origin, securityOrigin or profile
		// policy changed during inspection.
		vis, err := c.visibility(lctx, c.tgt, t.quick)
		if err != nil || vis != "visible" {
			return "", navErr
		}
		afterTop, err := c.topFrame(lctx, c.tgt)
		if err != nil {
			return "", navErr
		}
		afterOrigin, afterOK := verifiedFrameOrigin(afterTop)
		if !afterOK || afterTop.ID != c.frame || afterTop.LoaderID == "" || afterTop.LoaderID != c.loader || afterOrigin != approvedOrigin {
			return "", navErr
		}
		afterProf, devToolsOK := t.devToolsProfile(lctx, s.Profile)
		if !devToolsOK {
			return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
		}
		afterPolicy := afterProf.DevToolsOriginPolicy()
		if !afterPolicy.AllowsOrigin(approvedOrigin) {
			return "", blockedErr
		}
		if lctx.Err() != nil {
			return "", navErr
		}

		scrub := c.scrubProfile()
		body := formatStorageReport(approvedOrigin, areas, in.Prefix, limit, snap, cookieRes, cookieErr, cdpSW, afterPolicy, scrub)
		c.note("Inspected site storage")
		return fence.Wrap("browser storage", body), nil
	})
}

func verifiedFrameOrigin(f topFrame) (string, bool) {
	if f.UnreachableURL != "" {
		return "", false
	}
	urlOrigin, ok := profiles.ExtractHTTPOrigin(f.URL)
	if !ok {
		return "", false
	}
	if f.SecurityOrigin != "" {
		if strings.EqualFold(strings.TrimSpace(f.SecurityOrigin), "null") {
			return "", false
		}
		secOrigin, secOK := profiles.ExtractHTTPOrigin(f.SecurityOrigin)
		if !secOK || secOrigin != urlOrigin {
			return "", false
		}
	}
	return urlOrigin, true
}

func verifiedEvalOrigin(snap jsStorageSnapshot, approvedOrigin string) bool {
	evalOrigin, ok := profiles.ExtractHTTPOrigin(snap.Origin)
	if !ok || evalOrigin != approvedOrigin {
		return false
	}
	hrefOrigin, ok := profiles.ExtractHTTPOrigin(snap.Href)
	if !ok || hrefOrigin != approvedOrigin {
		return false
	}
	if snap.SelfOrigin != "" {
		selfOrigin, ok := profiles.ExtractHTTPOrigin(snap.SelfOrigin)
		if !ok || selfOrigin != approvedOrigin {
			return false
		}
	}
	return true
}

func cookieQueryURL(approvedOrigin, href string) string {
	u, err := url.Parse(href)
	if err != nil {
		return approvedOrigin + "/"
	}
	hrefOrigin, ok := profiles.ExtractHTTPOrigin(href)
	if !ok || hrefOrigin != approvedOrigin {
		return approvedOrigin + "/"
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return approvedOrigin + path
}

func cookieMatchesOrigin(c cdp.CookieMetadata, approvedOrigin string) bool {
	u, err := url.Parse(approvedOrigin)
	if err != nil {
		return false
	}
	origScheme := strings.ToLower(u.Scheme)
	origHost := strings.ToLower(u.Hostname())
	if origHost == "" {
		return false
	}
	if c.Secure && origScheme != "https" {
		return false
	}
	if !cookieDomainMatchesHost(c.Domain, origHost) {
		return false
	}
	if !cookiePartitionMatchesOrigin(c.PartitionKey, origScheme, origHost) {
		return false
	}
	return true
}

func cookieDomainMatchesHost(domain, host string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return false
	}
	if strings.HasPrefix(d, ".") {
		suffix := strings.TrimPrefix(d, ".")
		if suffix == "" {
			return false
		}
		if host == suffix {
			return true
		}
		if net.ParseIP(host) != nil {
			return false
		}
		return strings.HasSuffix(host, "."+suffix)
	}
	return host == strings.TrimSuffix(strings.TrimPrefix(d, "["), "]")
}

func cookiePartitionMatchesOrigin(pk *cdp.CookiePartitionKey, origScheme, origHost string) bool {
	if pk == nil {
		return true
	}
	if pk.HasCrossSiteAncestor {
		return false
	}
	if pk.TopLevelSite == "" {
		return false
	}
	pu, err := url.Parse(pk.TopLevelSite)
	if err != nil || pu.User != nil {
		return false
	}
	pScheme := strings.ToLower(pu.Scheme)
	pHost := strings.ToLower(pu.Hostname())
	if pScheme != origScheme || pHost == "" {
		return false
	}
	if origHost == pHost {
		return true
	}
	if net.ParseIP(origHost) != nil {
		return false
	}
	return strings.HasSuffix(origHost, "."+pHost)
}

func formatStorageReport(
	approvedOrigin string,
	areas []string,
	prefix string,
	limit int,
	snap jsStorageSnapshot,
	cookieRes cdp.CookieMetadataResult,
	cookieErr error,
	cdpSW cdp.ServiceWorkerSnapshot,
	policy profiles.DevToolsOriginPolicy,
	scrub func(string) string,
) string {
	var b strings.Builder
	cfg := debugsanitize.Config{
		Scrub:          scrub,
		Policy:         policy,
		IncludeQuery:   false,
		MaxInputBytes:  maxStorageRawValueBytes,
		MaxOutputBytes: maxStorageJSONOutBytes,
		MaxDepth:       4,
		MaxItems:       16,
		MaxValueChars:  maxStorageScalarOutChars,
	}

	safeOrigin := approvedOrigin
	if scrub != nil && scrub(safeOrigin) != safeOrigin {
		safeOrigin = debugsanitize.URLWithheld
	}
	fmt.Fprintf(&b, "origin: %s\n", safeOrigin)
	b.WriteString("read_only: true\n")
	if prefix != "" {
		fmt.Fprintf(&b, "prefix: %s\n", sanitizeStorageKey(prefix, scrub))
	}

	for i, area := range areas {
		// Preserve room for each later heading, counts and omission notice.
		end := maxStorageOutputBytes - 256*(len(areas)-i-1)
		switch area {
		case "local_storage":
			appendWebStorageSection(&b, end, "localStorage", snap.Local, cfg, scrub)
		case "session_storage":
			appendWebStorageSection(&b, end, "sessionStorage", snap.Session, cfg, scrub)
		case "cookies":
			appendCookiesSection(&b, end, approvedOrigin, prefix, limit, cookieRes, cookieErr, scrub)
		case "service_workers":
			appendServiceWorkersSection(&b, end, approvedOrigin, limit, snap, cdpSW, cfg)
		}
	}

	out := strings.TrimRight(b.String(), "\n")
	if len(out) > maxStorageOutputBytes {
		out = capText(out, maxStorageOutputBytes-len("\n[truncated]")) + "\n[truncated]"
	}
	return out
}

func appendWebStorageSection(b *strings.Builder, end int, label string, area *jsStorageArea, cfg debugsanitize.Config, scrub func(string) string) {
	if area == nil || !area.Available {
		fmt.Fprintf(b, "\n### %s\n(unavailable)\n", label)
		return
	}
	if area.Matched == 0 {
		if area.Total > 0 {
			fmt.Fprintf(b, "\n### %s (0 matching of %d)\n(none)\n", label, area.Total)
		} else {
			fmt.Fprintf(b, "\n### %s (0)\n(empty)\n", label)
		}
		return
	}
	header := fmt.Sprintf("\n### %s (%d matching", label, area.Matched)
	if area.Total != area.Matched {
		header += fmt.Sprintf(", %d total", area.Total)
	}
	if area.Truncated {
		header += ", truncated"
	}
	header += ")\n"

	lines := make([]string, 0, len(area.Entries))
	for _, entry := range area.Entries {
		safeKey := sanitizeStorageKey(entry.Key, scrub)
		var safeVal string
		switch {
		case entry.Unavailable:
			safeVal = "[unavailable]"
		case entry.Oversized:
			safeVal = "[withheld: oversized]"
		default:
			safeVal = sanitizeStorageValue(entry.Key, entry.Value, cfg)
		}
		lines = append(lines, fmt.Sprintf("%s = %s", safeKey, safeVal))
	}
	omitted := max(0, area.Matched-len(area.Entries))
	appendStorageRows(b, end, header, lines, omitted, "entries")
}

func sanitizeStorageKey(raw string, scrub func(string) string) string {
	clean := fence.Clean(raw)
	if debugsanitize.IsSensitiveValue(raw, scrub) || debugsanitize.IsSensitiveValue(clean, scrub) {
		return debugsanitize.Redacted
	}
	collapsed := strings.Join(strings.Fields(clean), " ")
	if collapsed == "" {
		return "(empty-key)"
	}
	return capText(collapsed, maxStorageKeyChars)
}

func sanitizeStorageValue(rawKey, rawVal string, cfg debugsanitize.Config) string {
	if cfg.Scrub != nil && cfg.Scrub(rawVal) != rawVal {
		return debugsanitize.Redacted
	}
	if debugsanitize.IsSensitiveKey(rawKey) || sanitizeStorageKey(rawKey, cfg.Scrub) == debugsanitize.Redacted {
		return debugsanitize.Redacted
	}
	if rawVal == "" {
		return `""`
	}
	if len(rawVal) > maxStorageRawValueBytes {
		return "[withheld: oversized]"
	}
	trimmed := strings.TrimSpace(rawVal)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		san, err := debugsanitize.SanitizeJSON([]byte(rawVal), cfg)
		if err == nil {
			out := string(san)
			if cfg.Scrub != nil && cfg.Scrub(out) != out {
				return debugsanitize.Redacted
			}
			return out
		}
		if errors.Is(err, debugsanitize.ErrOversizedPayload) || errors.Is(err, debugsanitize.ErrMaxDepthExceeded) {
			return "[withheld: oversized]"
		}
		return debugsanitize.Redacted
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		u, err := debugsanitize.SanitizeURL(trimmed, cfg)
		if err == nil {
			return u
		}
		return debugsanitize.URLWithheld
	}
	scalarCfg := cfg
	scalarCfg.MaxOutputBytes = maxStorageScalarOutChars
	txt, err := debugsanitize.SanitizeText(rawVal, scalarCfg)
	if err != nil {
		if errors.Is(err, debugsanitize.ErrOversizedPayload) {
			return "[withheld: oversized]"
		}
		return debugsanitize.Redacted
	}
	if txt == debugsanitize.MessageWithheld {
		return debugsanitize.Redacted
	}
	return txt
}

func appendCookiesSection(
	b *strings.Builder,
	end int,
	approvedOrigin string,
	prefix string,
	limit int,
	res cdp.CookieMetadataResult,
	cookieErr error,
	scrub func(string) string,
) {
	if cookieErr != nil {
		b.WriteString("\n### cookies (metadata only)\n(unavailable)\n")
		return
	}
	filtered := make([]cdp.CookieMetadata, 0, len(res.Cookies))
	for _, c := range res.Cookies {
		if !cookieMatchesOrigin(c, approvedOrigin) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(c.Name, prefix) {
			continue
		}
		filtered = append(filtered, c)
	}
	slices.SortFunc(filtered, func(a, b cdp.CookieMetadata) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Domain != b.Domain {
			return strings.Compare(a.Domain, b.Domain)
		}
		return strings.Compare(a.Path, b.Path)
	})
	if len(filtered) == 0 {
		b.WriteString("\n### cookies (metadata only; 0)\n(none)\n")
		return
	}
	take := min(len(filtered), limit)
	omitted := len(filtered) - take
	header := fmt.Sprintf("\n### cookies (metadata only; %d", len(filtered))
	if res.Truncated {
		header += ", source truncated"
	}
	header += ")\n"
	lines := make([]string, 0, take)
	for _, c := range filtered[:take] {
		lines = append(lines, formatCookieMetaLine(c, scrub))
	}
	appendStorageRows(b, end, header, lines, omitted, "cookies")
}

func formatCookieMetaLine(c cdp.CookieMetadata, scrub func(string) string) string {
	name := sanitizeCookieToken(c.Name, scrub)
	domain := sanitizeCookieToken(c.Domain, scrub)
	path := sanitizeCookieToken(c.Path, scrub)
	if path == "" {
		path = "/"
	}
	sameSite := sanitizeSameSite(c.SameSite)
	expires := "session"
	if !c.Session && c.Expires > 0 {
		expires = time.Unix(int64(c.Expires), 0).UTC().Format(time.RFC3339)
	}
	var line strings.Builder
	fmt.Fprintf(&line, "name=%s domain=%s path=%s httpOnly=%t secure=%t sameSite=%s expires=%s",
		name, domain, path, c.HTTPOnly, c.Secure, sameSite, expires)
	if c.PartitionKey != nil && c.PartitionKey.TopLevelSite != "" {
		part := sanitizeCookieToken(c.PartitionKey.TopLevelSite, scrub)
		fmt.Fprintf(&line, " partition=%s", part)
	}
	return line.String()
}

func sanitizeCookieToken(raw string, scrub func(string) string) string {
	clean := fence.Clean(raw)
	if debugsanitize.IsSensitiveValue(raw, scrub) || debugsanitize.IsSensitiveValue(clean, scrub) {
		return debugsanitize.Redacted
	}
	return capText(strings.Join(strings.Fields(clean), " "), maxStorageKeyChars)
}

func sanitizeSameSite(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "strict":
		return "Strict"
	case "lax":
		return "Lax"
	case "none":
		return "None"
	case "":
		return "unspecified"
	default:
		return "other"
	}
}

type mergedSW struct {
	Scope          string
	UpdateViaCache string
	Versions       []mergedSWVersion
}

type mergedSWVersion struct {
	Role              string // active, waiting, installing, version
	ScriptURL         string
	Status            string
	RunningStatus     string
	ControlledClients int
}

func appendServiceWorkersSection(
	b *strings.Builder,
	end int,
	approvedOrigin string,
	limit int,
	snap jsStorageSnapshot,
	cdpSW cdp.ServiceWorkerSnapshot,
	cfg debugsanitize.Config,
) {
	if !snap.SWChecked && !snap.SecureContext && !snap.SWSupported && (!cdpSW.Available || len(cdpSW.Registrations) == 0) {
		b.WriteString("\n### serviceWorkers\n(unavailable: origin is not a secure context)\n")
		return
	}

	// Index CDP registrations & versions strictly filtered to approvedOrigin.
	cdpByScope := map[string][]cdp.ServiceWorkerVersion{}
	regScopeByID := map[string]string{}
	for _, r := range cdpSW.Registrations {
		scopeKey, ok := canonicalSameOriginURL(r.ScopeURL, approvedOrigin)
		if !ok {
			continue
		}
		regScopeByID[r.RegistrationID] = scopeKey
	}
	for _, v := range cdpSW.Versions {
		scopeKey, ok := regScopeByID[v.RegistrationID]
		if !ok {
			continue
		}
		if _, ok := canonicalSameOriginURL(v.ScriptURL, approvedOrigin); !ok {
			continue
		}
		cdpByScope[scopeKey] = append(cdpByScope[scopeKey], v)
	}

	var regs []mergedSW
	truncated := snap.SWTruncated || cdpSW.Truncated
	if snap.SWChecked {
		// Partition-authoritative list from the document's own
		// navigator.serviceWorker.getRegistrations(), enriched with CDP
		// runningStatus/controlledClients for matching scope + scriptURL.
		for _, r := range snap.SWRegs {
			scopeKey, ok := canonicalSameOriginURL(r.Scope, approvedOrigin)
			if !ok {
				continue
			}
			m := mergedSW{
				Scope:          r.Scope,
				UpdateViaCache: sanitizeUpdateViaCache(r.UpdateViaCache),
			}
			cdpVers := cdpByScope[scopeKey]
			addSlot := func(role string, w *jsSWWorker) {
				if w == nil || w.ScriptURL == "" {
					return
				}
				scriptKey, ok := canonicalSameOriginURL(w.ScriptURL, approvedOrigin)
				if !ok {
					return
				}
				mv := mergedSWVersion{
					Role:      role,
					ScriptURL: w.ScriptURL,
					Status:    sanitizeSWStatus(w.State),
				}
				for _, cv := range cdpVers {
					cvKey, ok := canonicalSameOriginURL(cv.ScriptURL, approvedOrigin)
					if ok && cvKey == scriptKey && sanitizeSWStatus(cv.Status) == mv.Status {
						if cv.RunningStatus != "" {
							mv.RunningStatus = sanitizeSWRunning(cv.RunningStatus)
						}
						if cv.ControlledClients > mv.ControlledClients {
							mv.ControlledClients = cv.ControlledClients
						}
					}
				}
				m.Versions = append(m.Versions, mv)
			}
			addSlot("active", r.Active)
			addSlot("waiting", r.Waiting)
			addSlot("installing", r.Installing)
			regs = append(regs, m)
		}
	} else {
		// CDP alone cannot confirm which storage partition owns a registration.
		b.WriteString("\n### serviceWorkers\n(unavailable)\n")
		return
	}

	slices.SortFunc(regs, func(a, b mergedSW) int {
		return strings.Compare(a.Scope, b.Scope)
	})

	var controllerLine string
	if snap.SWController != nil && snap.SWController.ScriptURL != "" {
		if orig, ok := profiles.ExtractHTTPOrigin(snap.SWController.ScriptURL); ok && orig == approvedOrigin {
			safeScript, err := debugsanitize.SanitizeURL(snap.SWController.ScriptURL, cfg)
			if err != nil {
				safeScript = debugsanitize.URLWithheld
			}
			controllerLine = fmt.Sprintf("controller: %s state=%s", safeScript, sanitizeSWStatus(snap.SWController.State))
		}
	}

	if len(regs) == 0 && controllerLine == "" {
		b.WriteString("\n### serviceWorkers (0)\n(none)\n")
		return
	}

	take := min(len(regs), limit)
	omitted := len(regs) - take
	header := fmt.Sprintf("\n### serviceWorkers (%d", len(regs))
	if truncated {
		header += ", truncated"
	}
	header += ")\n"

	// A controller describes the current document, not another registration.
	// Keep it out of the row count and reserve room for the omission notice.
	if controllerLine != "" {
		reserve := 0
		if len(regs) > 0 {
			reserve = len(fmt.Sprintf("%d more registrations omitted.\n", len(regs)))
		}
		if b.Len()+len(header)+len(controllerLine)+1+reserve > end {
			controllerLine = "controller: [omitted]"
		}
		if b.Len()+len(header)+len(controllerLine)+1+reserve <= end {
			header += controllerLine + "\n"
		}
	}
	lines := make([]string, 0, take)
	for _, r := range regs[:take] {
		safeScope, err := debugsanitize.SanitizeURL(r.Scope, cfg)
		if err != nil {
			safeScope = debugsanitize.URLWithheld
		}
		var parts []string
		parts = append(parts, "scope="+safeScope)
		if r.UpdateViaCache != "" {
			parts = append(parts, "updateViaCache="+r.UpdateViaCache)
		}
		if len(r.Versions) == 0 {
			parts = append(parts, "workers=none")
		} else {
			wparts := make([]string, 0, len(r.Versions))
			for _, v := range r.Versions {
				safeScript, err := debugsanitize.SanitizeURL(v.ScriptURL, cfg)
				if err != nil {
					safeScript = debugsanitize.URLWithheld
				}
				desc := fmt.Sprintf("%s:%s status=%s", v.Role, safeScript, v.Status)
				if v.RunningStatus != "" {
					desc += " running=" + v.RunningStatus
				}
				if v.ControlledClients > 0 {
					desc += fmt.Sprintf(" clients=%d", v.ControlledClients)
				}
				wparts = append(wparts, desc)
			}
			parts = append(parts, strings.Join(wparts, "; "))
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	appendStorageRows(b, end, header, lines, omitted, "registrations")
}

func sanitizeUpdateViaCache(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "imports", "all", "none":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func sanitizeSWStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "new", "installing", "installed", "activating", "activated", "redundant", "parsed":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "unknown"
	}
}

func sanitizeSWRunning(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stopped", "starting", "running", "stopping":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "unknown"
	}
}

func canonicalSameOriginURL(raw, approvedOrigin string) (string, bool) {
	orig, ok := profiles.ExtractHTTPOrigin(raw)
	if !ok || orig != approvedOrigin {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return orig + path, true
}

// Write the summary even if no complete row fits in the remaining budget.
func appendStorageRows(b *strings.Builder, end int, header string, lines []string, omitted int, noun string) {
	b.WriteString(header)
	appendBoundedSection(b, "", lines, omitted, noun, end)
}
