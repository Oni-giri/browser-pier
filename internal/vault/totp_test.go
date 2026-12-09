package vault

import (
	"context"
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

// RFC 6238, Appendix B: 8 digits, 30 s steps, the ASCII seeds.
func TestTOTPRFC6238Vectors(t *testing.T) {
	seeds := map[string]string{
		"SHA1":   "12345678901234567890",
		"SHA256": "12345678901234567890123456789012",
		"SHA512": "1234567890123456789012345678901234567890123456789012345678901234",
	}
	vectors := []struct {
		at   int64
		want map[string]string
	}{
		{59, map[string]string{"SHA1": "94287082", "SHA256": "46119246", "SHA512": "90693936"}},
		{1111111109, map[string]string{"SHA1": "07081804", "SHA256": "68084774", "SHA512": "25091201"}},
		{1111111111, map[string]string{"SHA1": "14050471", "SHA256": "67062674", "SHA512": "99943326"}},
		{1234567890, map[string]string{"SHA1": "89005924", "SHA256": "91819424", "SHA512": "93441116"}},
		{2000000000, map[string]string{"SHA1": "69279037", "SHA256": "90698825", "SHA512": "38618901"}},
		{20000000000, map[string]string{"SHA1": "65353130", "SHA256": "77737706", "SHA512": "47863826"}},
	}
	for alg, seed := range seeds {
		secret := base32.StdEncoding.EncodeToString([]byte(seed))
		tp, err := ParseTOTP("otpauth://totp/Example:me?secret=" + secret + "&algorithm=" + alg + "&digits=8&period=30")
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		for _, v := range vectors {
			if got := tp.Code(time.Unix(v.at, 0)); got != v.want[alg] {
				t.Errorf("%s at %d: %s, want %s", alg, v.at, got, v.want[alg])
			}
		}
	}
}

func TestTOTPRawSecrets(t *testing.T) {
	seed := base32.StdEncoding.EncodeToString([]byte("12345678901234567890")) // GEZDGNBVGY3TQOJQ... with padding
	want := "287082"                                                          // the 6-digit SHA-1 code at 59 s
	for _, s := range []string{
		seed,
		strings.TrimRight(seed, "="),
		strings.ToLower(seed),
		"  gezd gnbv gy3t qojq gezd gnbv gy3t qojq  ",
		"otpauth://totp/Site:me?secret=" + strings.ToLower(strings.TrimRight(seed, "=")) + "&issuer=Site",
		"OTPAUTH://TOTP/x?secret=" + seed,
	} {
		tp, err := ParseTOTP(s)
		if err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		if got := tp.Code(time.Unix(59, 0)); got != want {
			t.Errorf("%q: %s, want %s", s, got, want)
		}
		if tp.Period() != 30*time.Second {
			t.Errorf("%q: period %s", s, tp.Period())
		}
	}
	// A 7-digit, 60 s code still comes out at its length.
	tp, err := ParseTOTP("otpauth://totp/x?secret=" + seed + "&digits=7&period=60")
	if err != nil || len(tp.Code(time.Unix(59, 0))) != 7 || tp.Period() != time.Minute {
		t.Fatalf("7 digits, 60 s: %v", err)
	}
	// The longest period taken: a day.
	if tp, err := ParseTOTP("otpauth://totp/x?secret=" + seed + "&period=86400"); err != nil || tp.Period() != 24*time.Hour {
		t.Fatalf("a day: %v", err)
	}
}

func TestTOTPRefusals(t *testing.T) {
	const secret = "the-secret-value-JBSWY3DPEHPK3PXP"
	for _, s := range []string{
		"steam://JBSWY3DPEHPK3PXP",
		"otpauth://hotp/x?secret=JBSWY3DPEHPK3PXP&counter=1",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&algorithm=MD5",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&digits=5",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&digits=9",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&period=0",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&period=-30",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&period=86401",
		"otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&period=10000000000",
		"otpauth://totp/x",
		"otpauth://totp/x?secret=not*base32",
		"https://example.com/?secret=JBSWY3DPEHPK3PXP",
		"",
		"1!",
		secret,
	} {
		_, err := ParseTOTP(s)
		if err == nil {
			t.Errorf("%q accepted", s)
			continue
		}
		if strings.Contains(err.Error(), "JBSWY3DPEHPK3PXP") || strings.Contains(err.Error(), "the-secret") {
			t.Errorf("%q: the error quotes the secret: %v", s, err)
		}
	}
}

func TestTOTPFreshCodeWaitsNearTheEnd(t *testing.T) {
	tp, err := ParseTOTP("JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatal(err)
	}
	const step = 1_000_020 // a step starts here: 33334 × 30 s
	for _, c := range []struct {
		at       time.Time
		wantWait time.Duration
	}{
		{time.Unix(step+20, 0), 0},                                // 10 s left
		{time.Unix(step+25, 0), 0},                                // exactly 5 s left: enough
		{time.Unix(step+26, 0), 4 * time.Second},                  // 4 s left
		{time.Unix(step+29, 500_000_000), 500 * time.Millisecond}, // 0.5 s left
	} {
		now := c.at
		var waited time.Duration
		code, err := tp.FreshCode(context.Background(), func() time.Time { return now }, func(_ context.Context, d time.Duration) error {
			waited += d
			now = now.Add(d)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if waited != c.wantWait {
			t.Errorf("at %v: waited %s, want %s", c.at, waited, c.wantWait)
		}
		if want := tp.Code(c.at.Add(c.wantWait)); code != want {
			t.Errorf("at %v: code %s, want the step's after the wait, %s", c.at, code, want)
		}
	}
	// A wait the caller cuts short returns its error, no code.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tp.FreshCode(ctx, func() time.Time { return time.Unix(step+29, 0) }, Sleep); err == nil {
		t.Fatal("a cancelled wait gave a code")
	}
}
