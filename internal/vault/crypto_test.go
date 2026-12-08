package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/pbkdf2"
)

func TestKDFBoundsAreCheckedBeforeDeriving(t *testing.T) {
	for _, k := range []kdf{
		{Type: kdfPBKDF2, Iterations: 99_999},
		{Type: kdfPBKDF2, Iterations: 2_000_001},
		{Type: kdfPBKDF2, Iterations: 0},
		{Type: kdfArgon2id, Iterations: 3, MemoryMiB: 1025, Parallelism: 4},
		{Type: kdfArgon2id, Iterations: 3, MemoryMiB: 0, Parallelism: 4},
		{Type: kdfArgon2id, Iterations: 0, MemoryMiB: 64, Parallelism: 4},
		{Type: kdfArgon2id, Iterations: 11, MemoryMiB: 64, Parallelism: 4},
		{Type: kdfArgon2id, Iterations: 3, MemoryMiB: 64, Parallelism: 0},
		{Type: kdfArgon2id, Iterations: 3, MemoryMiB: 64, Parallelism: 17},
		{Type: 2, Iterations: 600_000},
		{Type: -1, Iterations: 600_000},
	} {
		// A refused one returns at once: an absurd memory would take
		// gigabytes if it were derived.
		if _, err := masterKey("pw", "a@b.c", k); err == nil {
			t.Errorf("%+v was derived", k)
		}
	}
	for _, k := range []kdf{
		{Type: kdfPBKDF2, Iterations: 100_000},
		{Type: kdfArgon2id, Iterations: 1, MemoryMiB: 1, Parallelism: 1},
	} {
		if err := k.check(); err != nil {
			t.Errorf("%+v refused: %v", k, err)
		}
	}
}

func TestMasterKeyDerivations(t *testing.T) {
	// PBKDF2-SHA256 over the trimmed, lower-case email, 32 bytes.
	got, err := masterKey("correct horse", "  User@Example.COM ", kdf{Type: kdfPBKDF2, Iterations: 100_000})
	if err != nil {
		t.Fatal(err)
	}
	want := pbkdf2.Key([]byte("correct horse"), []byte("user@example.com"), 100_000, 32, sha256.New)
	if !bytes.Equal(got, want) {
		t.Fatal("PBKDF2 master key differs")
	}
	// Argon2id salted with the SHA-256 of that email, memory in MiB.
	got, err = masterKey("correct horse", "  User@Example.COM ", kdf{Type: kdfArgon2id, Iterations: 2, MemoryMiB: 2, Parallelism: 2})
	if err != nil {
		t.Fatal(err)
	}
	salt := sha256.Sum256([]byte("user@example.com"))
	if want := argon2.IDKey([]byte("correct horse"), salt[:], 2, 2*1024, 2, 32); !bytes.Equal(got, want) {
		t.Fatal("Argon2id master key differs")
	}
}

func TestStretchIsHKDFExpandWithoutExtract(t *testing.T) {
	master := bytes.Repeat([]byte{7}, 32)
	k, err := stretch(master)
	if err != nil {
		t.Fatal(err)
	}
	// HKDF-Expand's first block, T(1) = HMAC(PRK, info || 0x01), with the
	// master key itself as PRK.
	t1 := func(info string) []byte {
		m := hmac.New(sha256.New, master)
		m.Write([]byte(info))
		m.Write([]byte{1})
		return m.Sum(nil)
	}
	if !bytes.Equal(k.enc, t1("enc")) || !bytes.Equal(k.mac, t1("mac")) {
		t.Fatal("stretch isn't HKDF-Expand(masterKey, enc|mac)")
	}
}

func TestEncStringRoundTripAndKeys(t *testing.T) {
	a := newAccount(t, testEmail, "pw-12345", fastArgon)
	kr, err := unlock(a.password, a.email, a.kdf, a.encUserKey, a.encPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(keyBytes(kr.user), keyBytes(a.user)) || !kr.priv.Equal(a.priv) {
		t.Fatal("the unlocked keys aren't the account's")
	}
	// The email is normalized the same way on both sides.
	if _, err := unlock(a.password, "browserpier@example.com", a.kdf, a.encUserKey, a.encPrivateKey); err != nil {
		t.Fatalf("normalized email refused: %v", err)
	}
	if _, err := unlock("wrong", a.email, a.kdf, a.encUserKey, a.encPrivateKey); err == nil || !strings.Contains(err.Error(), "master password or the email is wrong") {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := unlock(a.password, "other@example.com", a.kdf, a.encUserKey, a.encPrivateKey); err == nil {
		t.Fatal("wrong email unlocked")
	}
	// An organization key, RSA-OAEP-SHA1, then an item key under it.
	ok := randomKey(t)
	got, err := kr.orgKey(encRSA(t, keyBytes(ok), &a.priv.PublicKey))
	if err != nil || !bytes.Equal(keyBytes(got), keyBytes(ok)) {
		t.Fatalf("org key: %v", err)
	}
	ik := randomKey(t)
	k, err := itemKey(ok, encSym(t, keyBytes(ik), ok))
	if err != nil || !bytes.Equal(keyBytes(k), keyBytes(ik)) {
		t.Fatalf("item key: %v", err)
	}
	if k, err := itemKey(ok, ""); err != nil || !bytes.Equal(keyBytes(k), keyBytes(ok)) {
		t.Fatal("no item key should mean the org key")
	}
	// A key that isn't 64 bytes is refused.
	if _, err := itemKey(ok, encSym(t, make([]byte, 32), ok)); err == nil {
		t.Fatal("a 32-byte item key was taken")
	}
	if _, err := kr.orgKey(encSym(t, keyBytes(ok), ok)); err == nil {
		t.Fatal("an org key of type 2 was taken")
	}
	for _, plain := range []string{"", "x", "exactly sixteen!", strings.Repeat("é", 40)} {
		s := encSym(t, []byte(plain), ok)
		out, err := decryptSym(s, ok)
		if err != nil || string(out) != plain {
			t.Fatalf("round trip of %q: %q, %v", plain, out, err)
		}
	}
}

// tamper flips one bit of part i (0 IV, 1 ciphertext, 2 MAC) of a type 2
// EncString.
func tamper(t *testing.T, s string, part int) string {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(s, "2."), "|")
	b, err := base64.StdEncoding.DecodeString(parts[part])
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0x10
	parts[part] = base64.StdEncoding.EncodeToString(b)
	return "2." + strings.Join(parts, "|")
}

func TestTamperedEncStringIsRefusedBeforeDecrypting(t *testing.T) {
	k := randomKey(t)
	s := encSym(t, []byte("the value"), k)
	for part, name := range []string{"IV", "ciphertext", "MAC"} {
		if _, err := decryptSym(tamper(t, s, part), k); !errors.Is(err, errMAC) {
			t.Errorf("flipped bit in the %s: %v, want the MAC refused", name, err)
		}
	}
	// The wrong key's MAC half refuses it too.
	if _, err := decryptSym(s, randomKey(t)); !errors.Is(err, errMAC) {
		t.Errorf("wrong key: %v", err)
	}
	// The MAC comes first: a value whose padding is bad but whose MAC is
	// right fails on padding, and the same with a wrong MAC fails on the
	// MAC, never reaching the padding.
	iv := make([]byte, aes.BlockSize)
	_, _ = rand.Read(iv)
	block, _ := aes.NewCipher(k.enc)
	ct := make([]byte, aes.BlockSize)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, bytes.Repeat([]byte{0}, aes.BlockSize)) // padding byte 0: invalid
	m := hmac.New(sha256.New, k.mac)
	m.Write(iv)
	m.Write(ct)
	enc := base64.StdEncoding.EncodeToString
	badPad := "2." + enc(iv) + "|" + enc(ct) + "|" + enc(m.Sum(nil))
	if _, err := decryptSym(badPad, k); err == nil || errors.Is(err, errMAC) || !strings.Contains(err.Error(), "padding") {
		t.Fatalf("bad padding with a right MAC: %v", err)
	}
	if _, err := decryptSym(tamper(t, badPad, 2), k); !errors.Is(err, errMAC) {
		t.Fatalf("bad padding with a wrong MAC: %v, want the MAC refused first", err)
	}
}

func TestUnpadIsStrict(t *testing.T) {
	block := func(tail ...byte) []byte {
		b := bytes.Repeat([]byte{'a'}, aes.BlockSize-len(tail))
		return append(b, tail...)
	}
	for _, b := range [][]byte{
		block(0),
		block(17),
		block(3, 2, 3),
		block(1, 2),
		{},
		bytes.Repeat([]byte{4}, 15),
	} {
		if _, err := unpad(b); err == nil {
			t.Errorf("unpad(%v) accepted", b)
		}
	}
	if out, err := unpad(block(3, 3, 3)); err != nil || len(out) != 13 {
		t.Fatalf("good padding: %d, %v", len(out), err)
	}
	if out, err := unpad(bytes.Repeat([]byte{16}, 16)); err != nil || len(out) != 0 {
		t.Fatalf("a whole block of padding: %d, %v", len(out), err)
	}
}

func TestUnknownEncStringTypesAreRefused(t *testing.T) {
	k := randomKey(t)
	good := encSym(t, []byte("v"), k)
	body := strings.TrimPrefix(good, "2.")
	for _, s := range []string{
		body,               // no header: legacy, never guessed
		"0." + body,        // AES-CBC without a MAC
		"1." + body,        // AES-128
		"3." + body,        // RSA-OAEP-SHA256
		"5." + body,        // RSA with a MAC
		"6." + body,        // RSA-OAEP-SHA1 with a MAC
		"7." + body,        // XChaCha (newer)
		"2.",               // empty
		"2.a|b",            // two parts
		"2." + body + "|x", // four parts
	} {
		if _, err := decryptSym(s, k); err == nil {
			t.Errorf("%.12q was decrypted", s)
		}
	}
	if _, err := decryptRSA(good, testRSA()); err == nil {
		t.Error("a type 2 value was taken as RSA")
	}
	// An unknown type is named by its number only, never by text that
	// could be a value stored unencrypted.
	if _, err := decryptSym("7."+body, k); err == nil || !strings.Contains(err.Error(), "(type 7)") {
		t.Errorf("type 7: %v", err)
	}
	for _, c := range []struct{ value, canary string }{{"secret.value", "secret"}, {"123.value", "123"}, {"ab.value", "ab"}, {".value", "(type"}} {
		_, err := decryptSym(c.value, k)
		if err == nil {
			t.Fatalf("%q was decrypted", c.value)
		}
		if strings.Contains(err.Error(), c.canary) {
			t.Errorf("%q: the error quotes it: %v", c.value, err)
		}
	}
}
