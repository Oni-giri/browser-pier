package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Config is how BrowserPier reaches the vault. ClientSecret and
// MasterPassword are secrets: never log, show or echo them.
type Config struct {
	URL            string // https://vault.example.com, or http:// on the local network
	Email          string // the account's email, the KDF's salt
	ClientID       string // the personal API key's client_id: user.<uuid>
	ClientSecret   string `json:"-"`
	MasterPassword string `json:"-"`
}

// Complete says whether every field is set.
func (c Config) Complete() bool {
	return c.URL != "" && c.Email != "" && c.ClientID != "" && c.ClientSecret != "" && c.MasterPassword != ""
}

func redactSecret(v string) string {
	if v == "" {
		return ""
	}
	return "[redacted]"
}

func redactURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[redacted]"
	}
	if u.User != nil {
		return u.Scheme + "://[redacted]@" + u.Host + u.Path
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// LogValue redacts ClientSecret, MasterPassword, and any URL userinfo for slog.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("url", redactURL(c.URL)),
		slog.String("email", c.Email),
		slog.String("client_id", c.ClientID),
		slog.String("client_secret", redactSecret(c.ClientSecret)),
		slog.String("master_password", redactSecret(c.MasterPassword)),
	)
}

// String redacts secret fields in fmt formatting.
func (c Config) String() string {
	return fmt.Sprintf("vault.Config{URL:%q Email:%q ClientID:%q ClientSecret:%q MasterPassword:%q}",
		redactURL(c.URL), c.Email, c.ClientID, redactSecret(c.ClientSecret), redactSecret(c.MasterPassword))
}

// GoString redacts secret fields in %#v formatting.
func (c Config) GoString() string { return c.String() }

// MarshalJSON redacts secret fields and any URL userinfo so json.Marshal and
// slog.JSONHandler on slices/wrapper structs cannot leak vault credentials.
func (c Config) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		URL      string `json:"url,omitempty"`
		Email    string `json:"email,omitempty"`
		ClientID string `json:"client_id,omitempty"`
	}{
		URL:      redactURL(c.URL),
		Email:    c.Email,
		ClientID: c.ClientID,
	})
}

var clientIDRE = regexp.MustCompile(`^user\.[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// CheckClientID checks a personal API key's client_id. An organization's
// key (organization.<uuid>) can't unlock anything, so it is refused.
func CheckClientID(id string) error {
	if !clientIDRE.MatchString(id) {
		return errors.New("the client ID must be a personal API key's: user. then the account's ID")
	}
	return nil
}

// Check checks the fields that are set. Its errors never echo a value.
func (c Config) Check() error {
	if c.URL != "" {
		if _, err := CheckURL(c.URL); err != nil {
			return err
		}
	}
	if e := strings.TrimSpace(c.Email); e != "" && (len(e) > 254 || !strings.Contains(e, "@") || strings.ContainsAny(e, " \t\r\n")) {
		return errors.New("the vault email isn't an email address")
	}
	if c.ClientID != "" {
		if err := CheckClientID(c.ClientID); err != nil {
			return err
		}
	}
	if len(c.ClientSecret) > 256 {
		return errors.New("the client secret is longer than 256 characters")
	}
	if len(c.MasterPassword) > 1024 {
		return errors.New("the master password is longer than 1024 characters")
	}
	return nil
}

// Options are the parts of a client tests replace.
type Options struct {
	// Lookup resolves the vault's host; nil is the system resolver.
	Lookup Lookup
	// Dial connects to one checked address; nil is a net.Dialer.
	Dial DialFunc
	// Now is the clock compared with the server's Date; nil is time.Now.
	Now func() time.Time
}

// Answer size limits: an item, a token or an error is small; a sync holds
// every item the account sees.
const (
	maxSmallAnswer = 1 << 20
	maxSyncAnswer  = 64 << 20
	requestTimeout = 30 * time.Second
	// MaxClockSkew is how far the server's clock may be from this one's
	// before Test warns: TOTP codes go by the host's clock.
	MaxClockSkew = 30 * time.Second
)

// The device BrowserPier signs in as. LinuxCLI: an automated client.
const (
	deviceType = "25"
	deviceName = "BrowserPier"
)

// Vaultwarden is a Backend on a Vaultwarden (or Bitwarden) server.
type Vaultwarden struct {
	cfg      Config
	base     *url.URL
	deviceID string
	client   *http.Client
	now      func() time.Time

	// mu makes calls one at a time: they are rare (the admin's picker, a
	// fill), and it keeps the token and keys simple.
	mu    sync.Mutex
	token string
	// sealed is the account as the last sign-in described it; keys are
	// its unlocked keys, kept while it doesn't change.
	sealed sealedAccount
	keys   *keyring
	// orgs are the confirmed organizations' keys, by ID, from the last
	// sync.
	orgs map[string]symKey
}

// sealedAccount is what a sign-in answers that the keys come from.
type sealedAccount struct {
	kdf        kdf
	userKey    string
	privateKey string
}

// NewVaultwarden makes a client for cfg, signing in as the device
// deviceID (one ID kept for good, so signing in again isn't a new
// device).
func NewVaultwarden(cfg Config, deviceID string, o Options) (*Vaultwarden, error) {
	if !cfg.Complete() {
		return nil, ErrNotConfigured
	}
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	base, err := CheckURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	if deviceID == "" {
		return nil, errors.New("no device ID")
	}
	lookup, dial := o.Lookup, o.Dial
	if lookup == nil {
		lookup = systemLookup
	}
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	return &Vaultwarden{
		cfg: cfg, base: base, deviceID: deviceID, now: now,
		client: &http.Client{
			Timeout: requestTimeout,
			Transport: &http.Transport{
				Proxy:               nil, // never HTTP_PROXY: the address check must see the real address
				DialContext:         pinnedDial(lookup, dial, base.Scheme == "http"),
				ForceAttemptHTTP2:   true,
				TLSHandshakeTimeout: 10 * time.Second,
				IdleConnTimeout:     90 * time.Second,
			},
			// A redirect could send the token elsewhere: a 3xx is final.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Close forgets the token and the unlocked keys and drops idle
// connections. A call after it signs in and unlocks again.
func (v *Vaultwarden) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.token, v.keys, v.orgs = "", nil, nil
	v.client.CloseIdleConnections()
}

// endpoint is the vault's URL with path (and its query, if any) appended.
func (v *Vaultwarden) endpoint(path string) string {
	u := *v.base
	path, u.RawQuery, _ = strings.Cut(path, "?")
	u.Path += path
	return u.String()
}

// tokenAnswer is the identity server's answer to a sign-in. Go's JSON
// decoder matches names whatever their case, so PascalCase (older
// servers) and camelCase both fill it.
type tokenAnswer struct {
	AccessToken    string `json:"access_token"`
	TokenType      string `json:"token_type"`
	Key            string `json:"Key"`
	PrivateKey     string `json:"PrivateKey"`
	Kdf            *int   `json:"Kdf"`
	KdfIterations  *int   `json:"KdfIterations"`
	KdfMemory      *int   `json:"KdfMemory"`
	KdfParallelism *int   `json:"KdfParallelism"`
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// signIn gets a token with the personal API key. v.mu must be held.
func (v *Vaultwarden) signIn(ctx context.Context) error {
	v.token = ""
	form := url.Values{
		"grant_type":        {"client_credentials"},
		"scope":             {"api"},
		"client_id":         {v.cfg.ClientID},
		"client_secret":     {v.cfg.ClientSecret},
		"device_identifier": {v.deviceID},
		"device_name":       {deviceName},
		"device_type":       {deviceType},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint("/identity/connect/token"), strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("signing in to the vault: bad request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var a tokenAnswer
	status, _, err := v.send(req, maxSmallAnswer, &a)
	switch {
	case err != nil:
		return fmt.Errorf("signing in to the vault: %w", err)
	case status == http.StatusBadRequest || status == http.StatusUnauthorized:
		return fmt.Errorf("the vault refused the sign-in (%d): check the client ID and client secret", status)
	case status != http.StatusOK:
		return fmt.Errorf("signing in to the vault: it answered %d", status)
	case a.AccessToken == "" || !strings.EqualFold(a.TokenType, "Bearer"):
		return errors.New("signing in to the vault: its answer has no bearer token")
	case a.Key == "" || a.PrivateKey == "" || a.Kdf == nil:
		return errors.New("signing in to the vault: its answer has no account keys")
	}
	sealed := sealedAccount{
		kdf:     kdf{Type: *a.Kdf, Iterations: deref(a.KdfIterations), MemoryMiB: deref(a.KdfMemory), Parallelism: deref(a.KdfParallelism)},
		userKey: a.Key, privateKey: a.PrivateKey,
	}
	if sealed != v.sealed {
		// A new master password, KDF or key: unlock again.
		v.sealed, v.keys, v.orgs = sealed, nil, nil
	}
	v.token = a.AccessToken
	return nil
}

// unlocked returns the account's keys, unlocking them the first time.
// v.mu must be held, after a sign-in.
func (v *Vaultwarden) unlocked() (*keyring, error) {
	if v.keys != nil {
		return v.keys, nil
	}
	kr, err := unlock(v.cfg.MasterPassword, v.cfg.Email, v.sealed.kdf, v.sealed.userKey, v.sealed.privateKey)
	if err != nil {
		return nil, fmt.Errorf("unlocking the vault: %w", err)
	}
	v.keys = kr
	return kr, nil
}

// get reads an API path as JSON into out, signing in first if need be,
// and once more if the token was refused. It returns the answer's status
// and headers. v.mu must be held.
func (v *Vaultwarden) get(ctx context.Context, path string, limit int64, out any) (int, http.Header, error) {
	for retried := false; ; retried = true {
		if v.token == "" {
			if err := v.signIn(ctx); err != nil {
				return 0, nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.endpoint(path), nil)
		if err != nil {
			return 0, nil, errors.New("reading the vault: bad request")
		}
		req.Header.Set("Authorization", "Bearer "+v.token)
		req.Header.Set("Accept", "application/json")
		status, h, err := v.send(req, limit, out)
		if err != nil {
			return 0, nil, fmt.Errorf("reading the vault: %w", err)
		}
		if status == http.StatusUnauthorized && !retried {
			v.token = "" // expired or revoked: sign in again, once
			continue
		}
		return status, h, nil
	}
}

// send does a request and decodes a 200's JSON into out. Neither an
// answer's body nor the request (it may hold the client secret) goes in
// an error.
func (v *Vaultwarden) send(req *http.Request, limit int64, out any) (int, http.Header, error) {
	resp, err := v.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the method and URL
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, errors.New("the vault didn't answer in time")
		}
		return 0, nil, fmt.Errorf("couldn't reach it: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSmallAnswer))
		return resp.StatusCode, resp.Header, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, nil, errors.New("its answer was cut short")
	}
	if int64(len(body)) > limit {
		return 0, nil, errors.New("its answer is too large")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return 0, nil, errors.New("its answer isn't the JSON expected")
	}
	return resp.StatusCode, resp.Header, nil
}

// The answers' shapes, as far as BrowserPier reads them.
type (
	syncAnswer struct {
		Profile struct {
			Email         string    `json:"email"`
			Organizations []orgJSON `json:"organizations"`
		} `json:"profile"`
		Collections []collectionJSON `json:"collections"`
		Ciphers     []cipherJSON     `json:"ciphers"`
	}
	orgJSON struct {
		ID     string `json:"id"`
		Key    string `json:"key"`
		Status int    `json:"status"`
	}
	collectionJSON struct {
		ID             string `json:"id"`
		OrganizationID string `json:"organizationId"`
		ReadOnly       bool   `json:"readOnly"`
	}
	cipherJSON struct {
		ID             string     `json:"id"`
		OrganizationID *string    `json:"organizationId"`
		CollectionIDs  []string   `json:"collectionIds"`
		Type           int        `json:"type"`
		Name           *string    `json:"name"`
		Key            *string    `json:"key"`
		Reprompt       int        `json:"reprompt"`
		DeletedDate    *string    `json:"deletedDate"`
		Login          *loginJSON `json:"login"`
	}
	loginJSON struct {
		Username *string   `json:"username"`
		Password *string   `json:"password"`
		Totp     *string   `json:"totp"`
		Uris     []uriJSON `json:"uris"`
	}
	uriJSON struct {
		URI   *string `json:"uri"`
		Match *int    `json:"match"`
	}
)

// Bitwarden's numbers.
const (
	orgConfirmed = 2 // an organization membership's status once confirmed
	cipherLogin  = 1 // a login item's type
)

// sync reads the account's whole vault and keeps the confirmed
// organizations' keys. v.mu must be held.
func (v *Vaultwarden) sync(ctx context.Context) (syncAnswer, http.Header, error) {
	var a syncAnswer
	status, h, err := v.get(ctx, "/api/sync?excludeDomains=true", maxSyncAnswer, &a)
	if err != nil {
		return a, nil, err
	}
	if status != http.StatusOK {
		return a, nil, fmt.Errorf("reading the vault: it answered %d", status)
	}
	if a.Profile.Email != "" && normalEmail(a.Profile.Email) != normalEmail(v.cfg.Email) {
		return a, nil, errors.New("the vault email isn't the email of the account the API key belongs to")
	}
	kr, err := v.unlocked()
	if err != nil {
		return a, nil, err
	}
	orgs := map[string]symKey{}
	for _, o := range a.Profile.Organizations {
		if o.Status != orgConfirmed || o.Key == "" {
			continue
		}
		k, err := kr.orgKey(o.Key)
		if err != nil {
			return a, nil, err
		}
		orgs[o.ID] = k
	}
	v.orgs = orgs
	return a, h, nil
}

// usable checks a cipher is one BrowserPier may use and returns the key
// its fields open with. Only items shared through a confirmed
// organization's collection count: never the account's own vault, nor an
// organization's item in no collection the account sees.
func (v *Vaultwarden) usable(c cipherJSON) (symKey, error) {
	switch {
	case c.OrganizationID == nil || *c.OrganizationID == "" || len(c.CollectionIDs) == 0:
		return symKey{}, &unavailable{"it isn't in an organization's collection"}
	case c.DeletedDate != nil:
		return symKey{}, &unavailable{"it is in the trash"}
	case c.Type != cipherLogin:
		return symKey{}, &unavailable{"it isn't a login"}
	}
	org, ok := v.orgs[*c.OrganizationID]
	if !ok {
		return symKey{}, &unavailable{"its organization hasn't confirmed BrowserPier's account"}
	}
	key := ""
	if c.Key != nil {
		key = *c.Key
	}
	return itemKey(org, key)
}

// summary decrypts a usable cipher's name and addresses.
func summary(c cipherJSON, k symKey) (ItemSummary, error) {
	name, err := decryptField(c.Name, k)
	if err != nil {
		return ItemSummary{}, fmt.Errorf("decrypting an item's name: %w", err)
	}
	// Any re-prompt counts (1 is the master password's), so one Bitwarden
	// adds later is never taken for none.
	s := ItemSummary{ID: c.ID, Name: name, Reprompt: c.Reprompt != 0}
	if l := c.Login; l != nil {
		s.HasUsername = l.Username != nil && *l.Username != ""
		s.HasPassword = l.Password != nil && *l.Password != ""
		s.HasTOTP = l.Totp != nil && *l.Totp != ""
		for _, u := range l.Uris {
			val, err := decryptField(u.URI, k)
			if err != nil {
				return ItemSummary{}, fmt.Errorf("decrypting an item's address: %w", err)
			}
			if val == "" {
				continue
			}
			uri := URI{Value: val}
			if u.Match != nil {
				m := Match(*u.Match)
				uri.Match = &m
			}
			s.URIs = append(s.URIs, uri)
		}
	}
	return s, nil
}

// Test signs in afresh, reads the vault and unlocks it.
func (v *Vaultwarden) Test(ctx context.Context) (TestResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.signIn(ctx); err != nil {
		return TestResult{}, err
	}
	a, h, err := v.sync(ctx)
	if err != nil {
		return TestResult{}, err
	}
	var r TestResult
	writable := 0
	for _, c := range a.Collections {
		if _, ok := v.orgs[c.OrganizationID]; !ok {
			continue
		}
		r.Collections++
		if !c.ReadOnly {
			writable++
		}
	}
	items, err := v.summaries(a)
	if err != nil {
		return TestResult{}, err
	}
	r.Items = len(items)
	if writable > 0 {
		r.Warnings = append(r.Warnings, fmt.Sprintf("BrowserPier's account can change items in %d %s. Give it Can view or Can view, except passwords.",
			writable, plural(writable, "collection", "collections")))
	}
	if r.Collections == 0 {
		r.Warnings = append(r.Warnings, "BrowserPier's account sees no collection. Share one with it from an organization, and confirm its membership.")
	}
	if d, err := http.ParseTime(h.Get("Date")); err == nil {
		if skew := v.now().Sub(d); skew > MaxClockSkew || skew < -MaxClockSkew {
			r.Warnings = append(r.Warnings, fmt.Sprintf("This server's clock is %s off the vault's. TOTP codes may be refused: set both clocks right (NTP).",
				skew.Abs().Round(time.Second)))
		}
	}
	return r, nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// ListItems is every usable login, for the picker.
func (v *Vaultwarden) ListItems(ctx context.Context) ([]ItemSummary, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	a, _, err := v.sync(ctx)
	if err != nil {
		return nil, err
	}
	return v.summaries(a)
}

// summaries are the usable logins of a sync, for ListItems and Test
// alike: an item BrowserPier may not use is skipped, but one it may use
// and can't open (a key or a value that doesn't decrypt) fails the whole
// call rather than vanish from the count. v.mu must be held.
func (v *Vaultwarden) summaries(a syncAnswer) ([]ItemSummary, error) {
	var out []ItemSummary
	for _, c := range a.Ciphers {
		k, err := v.usable(c)
		if errors.Is(err, ErrUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s, err := summary(c, k)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

var itemIDRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// cipher reads one item, fresh from the server, and the key its fields
// open with. v.mu must be held.
func (v *Vaultwarden) cipher(ctx context.Context, id string) (cipherJSON, symKey, error) {
	if !itemIDRE.MatchString(id) {
		return cipherJSON{}, symKey{}, &unavailable{"its ID isn't a vault item's"}
	}
	var c cipherJSON
	status, _, err := v.get(ctx, "/api/ciphers/"+url.PathEscape(id), maxSmallAnswer, &c)
	switch {
	case err != nil:
		return c, symKey{}, err
	case status == http.StatusNotFound:
		return c, symKey{}, &unavailable{"it was deleted or isn't shared with BrowserPier's account"}
	case status != http.StatusOK:
		return c, symKey{}, fmt.Errorf("reading the vault: it answered %d", status)
	case !strings.EqualFold(c.ID, id):
		return c, symKey{}, errors.New("reading the vault: it answered with another item")
	}
	if c.OrganizationID != nil && v.orgs[*c.OrganizationID].enc == nil {
		// An organization not seen yet (or keys not unlocked yet): sync
		// for its key, then judge.
		if _, _, err := v.sync(ctx); err != nil {
			return c, symKey{}, err
		}
	}
	k, err := v.usable(c)
	return c, k, err
}

// Summary is one usable login, as ListItems shows it.
func (v *Vaultwarden) Summary(ctx context.Context, id string) (ItemSummary, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	c, k, err := v.cipher(ctx, id)
	if err != nil {
		return ItemSummary{}, err
	}
	return summary(c, k)
}

// GetSecret fetches the item afresh and decrypts one field.
func (v *Vaultwarden) GetSecret(ctx context.Context, id string, field Field) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	c, k, err := v.cipher(ctx, id)
	if err != nil {
		return "", err
	}
	if c.Login == nil {
		return "", &unavailable{"it isn't a login"}
	}
	var enc *string
	switch field {
	case FieldUsername:
		enc = c.Login.Username
	case FieldPassword:
		enc = c.Login.Password
	case FieldTOTP:
		enc = c.Login.Totp
	default:
		return "", fmt.Errorf("no field %.20q", field)
	}
	val, err := decryptField(enc, k)
	if err != nil {
		return "", fmt.Errorf("decrypting the item's %s: %w", field, err)
	}
	if val == "" {
		return "", fmt.Errorf("the item has no %s", field)
	}
	return val, nil
}
