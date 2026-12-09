package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // RSA-OAEP with SHA-1 is what Bitwarden's type 4 keys use; not a signature
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// The KDFs an account may use, as the server numbers them.
const (
	kdfPBKDF2   = 0 // PBKDF2-HMAC-SHA256
	kdfArgon2id = 1
)

// Bounds checked before deriving anything: a server that answers with a
// huge memory or iteration count can't make BrowserPier spend gigabytes
// or minutes, and one that answers with a tiny one can't make a weak key
// look normal.
const (
	minPBKDF2Iterations = 100_000
	maxPBKDF2Iterations = 2_000_000
	minArgonMemoryMiB   = 1
	maxArgonMemoryMiB   = 1024
	minArgonIterations  = 1
	maxArgonIterations  = 10
	minArgonParallelism = 1
	maxArgonParallelism = 16
)

// kdf is an account's key derivation settings, from the token answer.
type kdf struct {
	Type        int
	Iterations  int
	MemoryMiB   int
	Parallelism int
}

// check refuses an unknown KDF or one outside the bounds, before any work.
func (k kdf) check() error {
	switch k.Type {
	case kdfPBKDF2:
		if k.Iterations < minPBKDF2Iterations || k.Iterations > maxPBKDF2Iterations {
			return fmt.Errorf("the account's PBKDF2 iterations (%d) are outside %d to %d", k.Iterations, minPBKDF2Iterations, maxPBKDF2Iterations)
		}
	case kdfArgon2id:
		switch {
		case k.MemoryMiB < minArgonMemoryMiB || k.MemoryMiB > maxArgonMemoryMiB:
			return fmt.Errorf("the account's Argon2id memory (%d MiB) is outside %d to %d MiB", k.MemoryMiB, minArgonMemoryMiB, maxArgonMemoryMiB)
		case k.Iterations < minArgonIterations || k.Iterations > maxArgonIterations:
			return fmt.Errorf("the account's Argon2id iterations (%d) are outside %d to %d", k.Iterations, minArgonIterations, maxArgonIterations)
		case k.Parallelism < minArgonParallelism || k.Parallelism > maxArgonParallelism:
			return fmt.Errorf("the account's Argon2id parallelism (%d) is outside %d to %d", k.Parallelism, minArgonParallelism, maxArgonParallelism)
		}
	default:
		return fmt.Errorf("the account uses a key derivation BrowserPier doesn't know (type %d)", k.Type)
	}
	return nil
}

// normalEmail is the email as the KDF salts with it.
func normalEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// masterKey derives the 32-byte master key from the master password, salted
// with the account's email (PBKDF2) or its SHA-256 (Argon2id).
func masterKey(password, email string, k kdf) ([]byte, error) {
	if err := k.check(); err != nil {
		return nil, err
	}
	salt := normalEmail(email)
	switch k.Type {
	case kdfPBKDF2:
		key, err := pbkdf2.Key(sha256.New, password, []byte(salt), k.Iterations, 32)
		if err != nil {
			return nil, errors.New("deriving the master key failed")
		}
		return key, nil
	default: // kdfArgon2id, the only other one check lets through
		s := sha256.Sum256([]byte(salt))
		return argon2.IDKey([]byte(password), s[:], uint32(k.Iterations), uint32(k.MemoryMiB)*1024, uint8(k.Parallelism), 32), nil //nolint:gosec // all three are bounded by check
	}
}

// symKey is a symmetric key as Bitwarden keeps them: 32 bytes of AES-256
// key, then 32 bytes of HMAC-SHA256 key.
type symKey struct{ enc, mac []byte }

func newSymKey(b []byte) (symKey, error) {
	if len(b) != 64 {
		return symKey{}, fmt.Errorf("a key is %d bytes, not 64", len(b))
	}
	return symKey{enc: b[0:32:32], mac: b[32:64:64]}, nil
}

// stretch makes the key that opens the user key: HKDF-Expand with SHA-256,
// the master key used directly as the pseudorandom key (no Extract step),
// info "enc" for the encryption half and "mac" for the MAC half.
func stretch(master []byte) (symKey, error) {
	enc, err := hkdf.Expand(sha256.New, master, "enc", 32)
	if err != nil {
		return symKey{}, errors.New("stretching the master key failed")
	}
	mac, err := hkdf.Expand(sha256.New, master, "mac", 32)
	if err != nil {
		return symKey{}, errors.New("stretching the master key failed")
	}
	return symKey{enc: enc, mac: mac}, nil
}

// The EncString types BrowserPier reads. Every other is refused.
const (
	encAESCBCHMAC  = 2 // AES-256-CBC, HMAC-SHA256: "2.<iv>|<ct>|<mac>"
	encRSAOAEPSHA1 = 4 // RSA-2048-OAEP-SHA1: "4.<data>"
)

// errMAC is a MAC that doesn't match: the wrong key, or data changed.
var errMAC = errors.New("its MAC doesn't match")

// encString is a parsed EncString. Its parts are ciphertext, never
// plaintext, but errors still never quote them.
type encString struct {
	typ         int
	iv, ct, mac []byte // type 2
	data        []byte // type 4
}

func parseEncString(s string) (encString, error) {
	head, body, ok := strings.Cut(s, ".")
	if !ok {
		// Headerless strings are a legacy form; never guess their type.
		return encString{}, errors.New("an encrypted value has no type")
	}
	b64 := base64.StdEncoding
	switch head {
	case "2":
		parts := strings.Split(body, "|")
		if len(parts) != 3 {
			return encString{}, errors.New("an AES-CBC value doesn't have three parts")
		}
		var e encString
		e.typ = encAESCBCHMAC
		var err error
		if e.iv, err = b64.DecodeString(parts[0]); err != nil || len(e.iv) != aes.BlockSize {
			return encString{}, errors.New("an AES-CBC value's IV isn't 16 bytes of base64")
		}
		if e.ct, err = b64.DecodeString(parts[1]); err != nil || len(e.ct) == 0 || len(e.ct)%aes.BlockSize != 0 {
			return encString{}, errors.New("an AES-CBC value's ciphertext isn't whole blocks of base64")
		}
		if e.mac, err = b64.DecodeString(parts[2]); err != nil || len(e.mac) != sha256.Size {
			return encString{}, errors.New("an AES-CBC value's MAC isn't 32 bytes of base64")
		}
		return e, nil
	case "4":
		data, err := b64.DecodeString(body)
		if err != nil || len(data) == 0 {
			return encString{}, errors.New("an RSA value isn't base64")
		}
		return encString{typ: encRSAOAEPSHA1, data: data}, nil
	}
	// Only a type number is quoted: a value that isn't an EncString at
	// all could be plaintext.
	if head != "" && len(head) <= 2 && strings.Trim(head, "0123456789") == "" {
		return encString{}, fmt.Errorf("an encrypted value is of a type BrowserPier doesn't read (type %s)", head)
	}
	return encString{}, errors.New("an encrypted value is of a type BrowserPier doesn't read")
}

// decryptSym opens a type 2 EncString with k. The MAC is checked, in
// constant time, before anything is decrypted.
func decryptSym(s string, k symKey) ([]byte, error) {
	e, err := parseEncString(s)
	if err != nil {
		return nil, err
	}
	if e.typ != encAESCBCHMAC {
		return nil, fmt.Errorf("expected an AES-CBC value, got type %d", e.typ)
	}
	m := hmac.New(sha256.New, k.mac)
	m.Write(e.iv)
	m.Write(e.ct)
	if !hmac.Equal(m.Sum(nil), e.mac) {
		return nil, errMAC
	}
	block, err := aes.NewCipher(k.enc)
	if err != nil {
		return nil, errors.New("the key isn't an AES-256 key")
	}
	out := make([]byte, len(e.ct))
	cipher.NewCBCDecrypter(block, e.iv).CryptBlocks(out, e.ct)
	return unpad(out)
}

// unpad strips PKCS#7 padding, checking every padding byte without
// branching on secret data.
func unpad(b []byte) ([]byte, error) {
	n := len(b)
	if n == 0 || n%aes.BlockSize != 0 {
		return nil, errors.New("bad padding")
	}
	last := b[n-1]
	p := int(last)
	good := subtle.ConstantTimeLessOrEq(1, p) & subtle.ConstantTimeLessOrEq(p, aes.BlockSize)
	for i := range aes.BlockSize {
		inPad := subtle.ConstantTimeLessOrEq(i+1, p)
		eq := subtle.ConstantTimeByteEq(b[n-1-i], last)
		good &= (inPad ^ 1) | eq
	}
	if good != 1 {
		return nil, errors.New("bad padding")
	}
	return b[:n-p], nil
}

// decryptRSA opens a type 4 EncString with the account's private key.
func decryptRSA(s string, priv *rsa.PrivateKey) ([]byte, error) {
	e, err := parseEncString(s)
	if err != nil {
		return nil, err
	}
	if e.typ != encRSAOAEPSHA1 {
		return nil, fmt.Errorf("expected an RSA-OAEP-SHA1 value, got type %d", e.typ)
	}
	out, err := rsa.DecryptOAEP(sha1.New(), nil, priv, e.data, nil) //nolint:gosec // the protocol's type 4
	if err != nil {
		return nil, errors.New("RSA decryption failed")
	}
	return out, nil
}

// keyring is an unlocked account: its user key and private key. It may
// stay in memory while the orchestrator runs; item values never do.
type keyring struct {
	user symKey
	priv *rsa.PrivateKey
}

// unlock opens the account's keys with its master password: the master
// key stretched opens the user key, which opens the private key.
func unlock(password, email string, k kdf, encUserKey, encPrivateKey string) (*keyring, error) {
	master, err := masterKey(password, email, k)
	if err != nil {
		return nil, err
	}
	stretched, err := stretch(master)
	if err != nil {
		return nil, err
	}
	raw, err := decryptSym(encUserKey, stretched)
	if errors.Is(err, errMAC) {
		return nil, errors.New("the master password or the email is wrong")
	}
	if err != nil {
		return nil, fmt.Errorf("opening the user key: %w", err)
	}
	user, err := newSymKey(raw)
	if err != nil {
		return nil, fmt.Errorf("opening the user key: %w", err)
	}
	der, err := decryptSym(encPrivateKey, user)
	if err != nil {
		return nil, fmt.Errorf("opening the private key: %w", err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("opening the private key: it isn't a PKCS#8 key")
	}
	priv, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("opening the private key: it isn't an RSA key")
	}
	return &keyring{user: user, priv: priv}, nil
}

// orgKey opens an organization's key, a type 4 EncString.
func (kr *keyring) orgKey(enc string) (symKey, error) {
	raw, err := decryptRSA(enc, kr.priv)
	if err != nil {
		return symKey{}, fmt.Errorf("opening an organization key: %w", err)
	}
	k, err := newSymKey(raw)
	if err != nil {
		return symKey{}, fmt.Errorf("opening an organization key: %w", err)
	}
	return k, nil
}

// itemKey is the key an item's fields are encrypted with: its own key,
// opened with the organization's, when it has one; else the
// organization's.
func itemKey(org symKey, enc string) (symKey, error) {
	if enc == "" {
		return org, nil
	}
	raw, err := decryptSym(enc, org)
	if err != nil {
		return symKey{}, fmt.Errorf("opening an item key: %w", err)
	}
	k, err := newSymKey(raw)
	if err != nil {
		return symKey{}, fmt.Errorf("opening an item key: %w", err)
	}
	return k, nil
}

// decryptField opens one of an item's encrypted strings; an absent one
// is "".
func decryptField(enc *string, k symKey) (string, error) {
	if enc == nil || *enc == "" {
		return "", nil
	}
	b, err := decryptSym(*enc, k)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
