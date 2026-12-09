package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// The test vectors are made here, the way the protocol says a client
// makes them: nothing is copied from Bitwarden's or Vaultwarden's code.

var testRSA = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

func randomKey(t *testing.T) symKey {
	t.Helper()
	b := make([]byte, 64)
	_, _ = rand.Read(b)
	k, err := newSymKey(b)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func keyBytes(k symKey) []byte { return append(append([]byte{}, k.enc...), k.mac...) }

// encSym makes a type 2 EncString.
func encSym(t *testing.T, plain []byte, k symKey) string {
	t.Helper()
	iv := make([]byte, aes.BlockSize)
	_, _ = rand.Read(iv)
	p := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte{}, plain...), make([]byte, p)...)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(p)
	}
	block, err := aes.NewCipher(k.enc)
	if err != nil {
		t.Fatal(err)
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	m := hmac.New(sha256.New, k.mac)
	m.Write(iv)
	m.Write(ct)
	b := base64.StdEncoding
	return "2." + b.EncodeToString(iv) + "|" + b.EncodeToString(ct) + "|" + b.EncodeToString(m.Sum(nil))
}

// encRSA makes a type 4 EncString.
func encRSA(t *testing.T, plain []byte, pub *rsa.PublicKey) string {
	t.Helper()
	ct, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	return "4." + base64.StdEncoding.EncodeToString(ct)
}

// account is a synthetic account: its master password, KDF and keys,
// sealed as a server keeps them.
type account struct {
	email, password string
	kdf             kdf
	user            symKey
	priv            *rsa.PrivateKey
	encUserKey      string
	encPrivateKey   string
}

var fastArgon = kdf{Type: kdfArgon2id, Iterations: 1, MemoryMiB: 1, Parallelism: 1}

func newAccount(t *testing.T, email, password string, k kdf) *account {
	t.Helper()
	a := &account{email: email, password: password, kdf: k, user: randomKey(t), priv: testRSA()}
	master, err := masterKey(password, email, k)
	if err != nil {
		t.Fatal(err)
	}
	stretched, err := stretch(master)
	if err != nil {
		t.Fatal(err)
	}
	a.encUserKey = encSym(t, keyBytes(a.user), stretched)
	der, err := x509.MarshalPKCS8PrivateKey(a.priv)
	if err != nil {
		t.Fatal(err)
	}
	a.encPrivateKey = encSym(t, der, a.user)
	return a
}

// org is an organization the account belongs to.
type org struct {
	id     string
	key    symKey
	status int
}

// item is a cipher to serve.
type item struct {
	id, org                  string
	typ                      int
	name                     string
	username, password, totp string
	uris                     []URI
	ownKey, deleted          bool
	reprompt                 int  // Bitwarden's number: 1, the master password
	unassigned               bool // in no collection the account sees
	corrupt                  bool // its name doesn't decrypt
}

// fakeVault is a Vaultwarden-like server for one account.
type fakeVault struct {
	t           *testing.T
	acct        *account
	orgs        []org
	collections []map[string]any
	items       []item
	pascal      bool

	mu        sync.Mutex
	token     string
	signIns   int
	forms     []url.Values
	expire    bool   // the next API call answers 401
	tokenCode int    // non-zero: the token endpoint answers this, with echo in its body
	apiCode   int    // non-zero: API calls answer this, with echo in their body
	echo      string // what an error answer's body says
	badJSON   bool   // the sync answer isn't JSON, and echoes
	srv       *httptest.Server
}

const (
	testOrg   = "11111111-1111-4111-8111-111111111111"
	testEmail = "BrowserPier@Example.com "
)

func newFakeVault(t *testing.T, a *account) *fakeVault {
	t.Helper()
	f := &fakeVault{t: t, acct: a, orgs: []org{{id: testOrg, key: randomKey(t), status: orgConfirmed}}, token: "tok-1"}
	f.collections = []map[string]any{{"id": "c1", "organizationId": testOrg, "readOnly": true, "hidePasswords": true}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeVault) orgKey(id string) symKey {
	for _, o := range f.orgs {
		if o.id == id {
			return o.key
		}
	}
	return f.acct.user // a personal item
}

// cipherJSON is it as the server sends it.
func (f *fakeVault) cipherJSON(it item) map[string]any {
	k := f.orgKey(it.org)
	c := map[string]any{"id": it.id, "type": it.typ, "reprompt": 0, "collectionIds": []string{"c1"}, "object": "cipherDetails"}
	if it.unassigned {
		c["collectionIds"] = []string{}
	}
	if it.org != "" {
		c["organizationId"] = it.org
	} else {
		c["organizationId"] = nil
	}
	if it.reprompt != 0 {
		c["reprompt"] = it.reprompt
	}
	if it.deleted {
		c["deletedDate"] = "2026-12-01T00:00:00Z"
	}
	if it.ownKey {
		ik := randomKey(f.t)
		c["key"] = encSym(f.t, keyBytes(ik), k)
		k = ik
	}
	enc := func(s string) any {
		if s == "" {
			return nil
		}
		return encSym(f.t, []byte(s), k)
	}
	c["name"] = enc(it.name)
	if it.corrupt {
		c["name"] = encSym(f.t, []byte(it.name), randomKey(f.t)) // another key: its MAC fails
	}
	if it.typ == cipherLogin {
		var uris []map[string]any
		for _, u := range it.uris {
			m := map[string]any{"uri": enc(u.Value), "match": nil}
			if u.Match != nil {
				m["match"] = int(*u.Match)
			}
			uris = append(uris, m)
		}
		c["login"] = map[string]any{"username": enc(it.username), "password": enc(it.password), "totp": enc(it.totp), "uris": uris}
	}
	return c
}

func (f *fakeVault) write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(recase(v, f.pascal))
}

func (f *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/identity/connect/token":
		_ = r.ParseForm()
		f.forms = append(f.forms, r.PostForm)
		if f.tokenCode != 0 {
			http.Error(w, f.echo, f.tokenCode)
			return
		}
		if r.PostForm.Get("client_secret") != "the-client-secret" && !strings.HasPrefix(r.PostForm.Get("client_secret"), "canary") {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusBadRequest)
			return
		}
		f.signIns++
		f.write(w, map[string]any{
			"access_token": f.token, "expires_in": 3600, "token_type": "Bearer", "scope": "api",
			"Key": f.acct.encUserKey, "PrivateKey": f.acct.encPrivateKey,
			"Kdf": f.acct.kdf.Type, "KdfIterations": f.acct.kdf.Iterations, "KdfMemory": f.acct.kdf.MemoryMiB, "KdfParallelism": f.acct.kdf.Parallelism,
		})
		return
	case r.Header.Get("Authorization") != "Bearer "+f.token:
		http.Error(w, "", http.StatusUnauthorized)
		return
	case f.expire:
		f.expire = false
		http.Error(w, "", http.StatusUnauthorized)
		return
	case f.apiCode != 0:
		http.Error(w, f.echo, f.apiCode)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/sync":
		if f.badJSON {
			_, _ = w.Write([]byte("<html>" + f.echo))
			return
		}
		var orgs []map[string]any
		for _, o := range f.orgs {
			orgs = append(orgs, map[string]any{"id": o.id, "key": encRSA(f.t, keyBytes(o.key), &f.acct.priv.PublicKey), "status": o.status, "type": 2})
		}
		var ciphers []map[string]any
		for _, it := range f.items {
			ciphers = append(ciphers, f.cipherJSON(it))
		}
		f.write(w, map[string]any{
			"profile":     map[string]any{"email": strings.TrimSpace(strings.ToLower(f.acct.email)), "organizations": orgs},
			"collections": f.collections, "ciphers": ciphers, "object": "sync",
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/ciphers/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/ciphers/")
		for _, it := range f.items {
			if it.id == id {
				f.write(w, f.cipherJSON(it))
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// recase gives every object key a first letter in upper case (pascal) or
// lower case, as older and newer servers write them.
func recase(v any, pascal bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			r, n := utf8.DecodeRuneInString(k)
			if pascal {
				k = string(unicode.ToUpper(r)) + k[n:]
			} else {
				k = string(unicode.ToLower(r)) + k[n:]
			}
			out[k] = recase(val, pascal)
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = recase(e, pascal)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = recase(e, pascal)
		}
		return out
	}
	return v
}

// config is a configuration for the fake server.
func (f *fakeVault) config() Config {
	return Config{URL: f.srv.URL, Email: testEmail, ClientID: "user.22222222-2222-4222-8222-222222222222",
		ClientSecret: "the-client-secret", MasterPassword: f.acct.password}
}

// options reach the fake server, whatever host the URL names: names
// resolve to a loopback address and dials go to the server.
func (f *fakeVault) options() Options {
	addr := f.srv.Listener.Addr().String()
	return Options{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		Now: time.Now,
	}
}

func (f *fakeVault) client(t *testing.T) *Vaultwarden {
	t.Helper()
	v, err := NewVaultwarden(f.config(), "33333333-3333-4333-8333-333333333333", f.options())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	return v
}

func matchOf(m Match) *Match { return &m }

// set changes the server's state under its lock.
func (f *fakeVault) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeVault) signInCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signIns
}
