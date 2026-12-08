package seedimport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/Oni-giri/browser-pier/internal/archive"
)

// ExportCookie is one cookie read from a profile, as CDP's
// Storage.getCookies gives it.
type ExportCookie struct {
	Name     string
	Value    string
	Domain   string
	Path     string
	Expires  float64 // seconds since the epoch; -1 for a session cookie
	HTTPOnly bool
	Secure   bool
	Session  bool
	// SameSite is "Strict", "Lax", "None", or "" for Chromium's unspecified.
	SameSite     string
	PartitionKey *PartitionKey
}

// cdpCookie is a cookie in Storage.getCookies' answer.
type cdpCookie struct {
	Name               string          `json:"name"`
	Value              string          `json:"value"`
	Domain             string          `json:"domain"`
	Path               string          `json:"path"`
	Expires            float64         `json:"expires"`
	HTTPOnly           bool            `json:"httpOnly"`
	Secure             bool            `json:"secure"`
	Session            bool            `json:"session"`
	SameSite           string          `json:"sameSite"`
	PartitionKey       json.RawMessage `json:"partitionKey"`
	PartitionKeyOpaque bool            `json:"partitionKeyOpaque"`
}

func (c *cdpClient) allCookies(ctx context.Context) ([]cdpCookie, error) {
	var r struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := c.call(ctx, "", "Storage.getCookies", nil, &r); err != nil {
		return nil, err
	}
	return r.Cookies, nil
}

// ReadCookies reads every cookie of the offline browser behind controlSock
// over browser-level CDP (Storage.getCookies). Errors never quote a cookie.
func ReadCookies(ctx context.Context, controlSock string) ([]ExportCookie, error) {
	return readCookiesVia(ctx, unixHTTPClient(controlSock), "http://control/cdp")
}

func readCookiesVia(ctx context.Context, client *http.Client, baseURL string) ([]ExportCookie, error) {
	c, err := dialCDP(ctx, client, baseURL)
	if err != nil {
		return nil, errors.New("couldn't connect to the export browser")
	}
	defer c.close()
	raw, err := c.allCookies(ctx)
	if err != nil {
		return nil, errors.New("couldn't read the profile's cookies")
	}
	out := make([]ExportCookie, 0, len(raw))
	for _, ck := range raw {
		if ck.PartitionKeyOpaque {
			continue // partitioned on an opaque site: nothing could set it again
		}
		pk, ok := cdpPartitionKey(ck.PartitionKey)
		if !ok {
			continue
		}
		out = append(out, ExportCookie{
			Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path,
			Expires: ck.Expires, HTTPOnly: ck.HTTPOnly, Secure: ck.Secure, Session: ck.Session,
			SameSite: ck.SameSite, PartitionKey: pk,
		})
	}
	return out, nil
}

// cdpPartitionKey reads a cookie's partition key: an object in current
// Chromium, a top-level site string in older ones. ok is false for one
// that is neither.
func cdpPartitionKey(raw json.RawMessage) (*PartitionKey, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, true
	}
	var site string
	if json.Unmarshal(t, &site) == nil {
		if site == "" {
			return nil, true
		}
		return &PartitionKey{TopLevelSite: site}, true
	}
	var pk PartitionKey
	if json.Unmarshal(t, &pk) != nil || pk.TopLevelSite == "" {
		return nil, false
	}
	return &pk, true
}

// Export is what a profile's cookie export read, grouped by registrable
// domain, for the admin to choose from. It lives in memory only, and its
// values never reach a log, an error or a page: only counts and domains do.
type Export struct {
	// Domains summarizes each registrable domain, sorted.
	Domains []DomainSummary
	// SessionCookies counts the session cookies that came back after the
	// browser stopped (Chromium keeps them across a graceful stop).
	SessionCookies int
	// StorageLeftOut says why localStorage was left out, nil if it wasn't.
	StorageLeftOut error
	cookies        map[string][]ExportCookie
	storage        map[string][]OriginStorage
}

// NewExport groups cookies and localStorage by registrable domain.
// storageErr is why localStorage couldn't be read (storage is then empty).
func NewExport(cookies []ExportCookie, storage []OriginStorage, storageErr error) *Export {
	e := &Export{StorageLeftOut: storageErr, cookies: map[string][]ExportCookie{}, storage: map[string][]OriginStorage{}}
	for _, ck := range cookies {
		_, reg := normalizeCookieKey(CookieKey{Domain: ck.Domain})
		if reg == "" {
			continue // no domain to list it under, or to export it for
		}
		e.cookies[reg] = append(e.cookies[reg], ck)
		if ck.Session {
			e.SessionCookies++
		}
	}
	for _, o := range storage {
		if len(o.Entries) > 0 {
			e.storage[o.RegDomain] = append(e.storage[o.RegDomain], o)
		}
	}
	for _, list := range e.storage {
		sort.Slice(list, func(i, j int) bool { return list[i].Origin < list[j].Origin })
	}
	doms := map[string]bool{}
	for d := range e.cookies {
		doms[d] = true
	}
	for d := range e.storage {
		doms[d] = true
	}
	for d := range doms {
		sum := DomainSummary{Domain: d}
		for _, ck := range e.cookies[d] {
			sum.Cookies++
			if ck.HTTPOnly {
				sum.HTTPOnly++
			}
			if ck.Secure {
				sum.Secure++
			}
			if !ck.Session && ck.Expires > 0 {
				if exp := time.Unix(int64(ck.Expires), 0).UTC(); exp.After(sum.LatestExpiry) {
					sum.LatestExpiry = exp
				}
			}
		}
		for _, o := range e.storage[d] {
			sum.HasLocalStorage = true
			sum.StorageOrigins++
			sum.StorageKeys += len(o.Entries)
		}
		e.Domains = append(e.Domains, sum)
	}
	sort.Slice(e.Domains, func(i, j int) bool { return e.Domains[i].Domain < e.Domains[j].Domain })
	return e
}

// Has reports whether domain is one of e's registrable domains.
func (e *Export) Has(domain string) bool {
	return len(e.cookies[domain]) > 0 || len(e.storage[domain]) > 0
}

// Counts returns how many cookies and localStorage keys domains hold.
func (e *Export) Counts(domains []string) (cookies, keys int) {
	for _, d := range domains {
		cookies += len(e.cookies[d])
		for _, o := range e.storage[d] {
			keys += len(o.Entries)
		}
	}
	return cookies, keys
}

// Encrypt writes the cookies and localStorage of domains to w as
// Playwright storageState JSON, encrypted with age and passphrase (see
// archive.Encrypt): `age -d` gives the JSON. It is streamed: nothing is
// written to disk. On an error w holds a cut-off stream that fails to
// decrypt; the caller must not finish it any other way.
func (e *Export) Encrypt(w io.Writer, domains []string, passphrase string) error {
	enc, err := archive.Encrypt(w, passphrase)
	if err != nil {
		return err
	}
	if err := e.writeState(enc, domains); err != nil {
		return err
	}
	return enc.Close()
}

// stateCookie is a cookie in Playwright's storageState, as Playwright's
// own Chromium export writes it: sameSite defaults to Lax, and a
// partition key is its top-level site plus _crHasCrossSiteAncestor.
type stateCookie struct {
	Name                   string  `json:"name"`
	Value                  string  `json:"value"`
	Domain                 string  `json:"domain"`
	Path                   string  `json:"path"`
	Expires                float64 `json:"expires"`
	HTTPOnly               bool    `json:"httpOnly"`
	Secure                 bool    `json:"secure"`
	SameSite               string  `json:"sameSite"`
	PartitionKey           string  `json:"partitionKey,omitempty"`
	CrHasCrossSiteAncestor *bool   `json:"_crHasCrossSiteAncestor,omitempty"`
}

type stateOrigin struct {
	Origin       string      `json:"origin"`
	LocalStorage []stateItem `json:"localStorage"`
}

type stateItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func toStateCookie(ck ExportCookie) stateCookie {
	sc := stateCookie{
		Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path,
		Expires: ck.Expires, HTTPOnly: ck.HTTPOnly, Secure: ck.Secure, SameSite: ck.SameSite,
	}
	if ck.Session || sc.Expires <= 0 {
		sc.Expires = -1
	}
	switch sc.SameSite {
	case "Strict", "Lax", "None":
	default:
		sc.SameSite = "Lax"
	}
	if ck.PartitionKey != nil {
		cross := ck.PartitionKey.HasCrossSiteAncestor
		sc.PartitionKey = ck.PartitionKey.TopLevelSite
		sc.CrHasCrossSiteAncestor = &cross
	}
	return sc
}

// writeState writes storageState JSON for domains, one item at a time.
func (e *Export) writeState(w io.Writer, domains []string) error {
	sel := append([]string(nil), domains...)
	sort.Strings(sel)
	bw := bufio.NewWriter(w)
	item := func(first bool, v any) error {
		if !first {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = bw.Write(b)
		return err
	}
	if _, err := bw.WriteString(`{"cookies":[`); err != nil {
		return err
	}
	first := true
	for _, d := range sel {
		cks := append([]ExportCookie(nil), e.cookies[d]...)
		sort.SliceStable(cks, func(i, j int) bool {
			if cks[i].Domain != cks[j].Domain {
				return cks[i].Domain < cks[j].Domain
			}
			if cks[i].Path != cks[j].Path {
				return cks[i].Path < cks[j].Path
			}
			return cks[i].Name < cks[j].Name
		})
		for _, ck := range cks {
			if err := item(first, toStateCookie(ck)); err != nil {
				return err
			}
			first = false
		}
	}
	if _, err := bw.WriteString(`],"origins":[`); err != nil {
		return err
	}
	first = true
	for _, d := range sel {
		for _, o := range e.storage[d] {
			so := stateOrigin{Origin: o.Origin, LocalStorage: make([]stateItem, 0, len(o.Entries))}
			for k, v := range o.Entries {
				so.LocalStorage = append(so.LocalStorage, stateItem{k, v})
			}
			sort.Slice(so.LocalStorage, func(i, j int) bool { return so.LocalStorage[i].Name < so.LocalStorage[j].Name })
			if err := item(first, so); err != nil {
				return err
			}
			first = false
		}
	}
	if _, err := bw.WriteString("]}\n"); err != nil {
		return err
	}
	return bw.Flush()
}
