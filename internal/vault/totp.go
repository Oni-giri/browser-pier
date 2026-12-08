package vault

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // HMAC-SHA1 is RFC 6238's default and what most sites use
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TOTP is a time-based one-time password generator (RFC 6238), as an
// item's TOTP field describes it. Its secret is as secret as a
// password: never log or show it, or a code.
type TOTP struct {
	secret    []byte
	algorithm string // SHA1, SHA256 or SHA512
	digits    int    // 6 to 8
	period    int    // seconds
}

// errTOTP never quotes the field: it holds the secret.
var errTOTP = errors.New("the item's TOTP field isn't a TOTP secret BrowserPier can use")

// ParseTOTP reads an item's TOTP field: a base32 secret (any case, with or
// without spaces and = padding) or an otpauth://totp/ URI. Steam codes and
// counter-based (HOTP) ones are refused.
func ParseTOTP(field string) (TOTP, error) {
	field = strings.TrimSpace(field)
	t := TOTP{algorithm: "SHA1", digits: 6, period: 30}
	lower := strings.ToLower(field)
	switch {
	case strings.HasPrefix(lower, "steam://"):
		return TOTP{}, errors.New("steam:// codes aren't supported")
	case strings.HasPrefix(lower, "otpauth://"):
		u, err := url.Parse(field)
		if err != nil {
			return TOTP{}, errTOTP // url's error quotes the URI
		}
		switch strings.ToLower(u.Host) {
		case "totp":
		case "hotp":
			return TOTP{}, errors.New("counter-based (HOTP) codes aren't supported")
		default:
			return TOTP{}, errTOTP
		}
		q := u.Query()
		if t.secret, err = decodeBase32(q.Get("secret")); err != nil {
			return TOTP{}, err
		}
		if a := q.Get("algorithm"); a != "" {
			t.algorithm = strings.ToUpper(a)
		}
		if d := q.Get("digits"); d != "" {
			if t.digits, err = strconv.Atoi(d); err != nil {
				return TOTP{}, errTOTP
			}
		}
		if p := q.Get("period"); p != "" {
			if t.period, err = strconv.Atoi(p); err != nil {
				return TOTP{}, errTOTP
			}
		}
	case strings.Contains(lower, "://"):
		return TOTP{}, errTOTP
	default:
		var err error
		if t.secret, err = decodeBase32(field); err != nil {
			return TOTP{}, err
		}
	}
	switch {
	case t.algorithm != "SHA1" && t.algorithm != "SHA256" && t.algorithm != "SHA512":
		return TOTP{}, fmt.Errorf("the TOTP algorithm %.10q isn't supported: want SHA1, SHA256 or SHA512", t.algorithm)
	case t.digits < 6 || t.digits > 8:
		return TOTP{}, fmt.Errorf("TOTP codes of %d digits aren't supported: want 6 to 8", t.digits)
	case t.period <= 0 || t.period > maxTOTPPeriod:
		return TOTP{}, errors.New("the TOTP period must be 1 second to 1 day")
	}
	return t, nil
}

// maxTOTPPeriod is the longest period taken, in seconds: a day, far over
// any real one and far under what a time.Duration holds.
const maxTOTPPeriod = 86400

func decodeBase32(s string) ([]byte, error) {
	s = strings.ToUpper(strings.TrimRight(strings.ReplaceAll(s, " ", ""), "="))
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil || len(b) == 0 {
		return nil, errTOTP
	}
	return b, nil
}

// Period is how long each code lasts.
func (t TOTP) Period() time.Duration { return time.Duration(t.period) * time.Second }

// Code is the code for the step at holds.
func (t TOTP) Code(at time.Time) string {
	var h func() hash.Hash
	switch t.algorithm {
	case "SHA256":
		h = sha256.New
	case "SHA512":
		h = sha512.New
	default:
		h = sha1.New
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/int64(t.period))) //nolint:gosec // times before 1970 aren't asked for
	m := hmac.New(h, t.secret)
	m.Write(counter[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range t.digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", t.digits, n%mod)
}

// MinCodeLife is the least time a code returned by FreshCode has left: a
// code about to expire would often be refused by the time it is typed.
const MinCodeLife = 5 * time.Second

// FreshCode returns a code with at least MinCodeLife left: when the
// current step ends sooner, it waits (with sleep) for the next one first.
func (t TOTP) FreshCode(ctx context.Context, now func() time.Time, sleep func(context.Context, time.Duration) error) (string, error) {
	at := now()
	p := int64(t.period)
	left := time.Duration(p-at.Unix()%p)*time.Second - time.Duration(at.Nanosecond())
	if left < MinCodeLife {
		if err := sleep(ctx, left); err != nil {
			return "", err
		}
		at = now()
	}
	return t.Code(at), nil
}

// Sleep waits d, or until ctx ends: FreshCode's sleep outside tests.
func Sleep(ctx context.Context, d time.Duration) error {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
