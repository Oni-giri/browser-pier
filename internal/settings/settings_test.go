package settings

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Oni-giri/browser-pier/internal/db"
	"github.com/Oni-giri/browser-pier/internal/profiles"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "browserpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return New(d)
}

func TestDefaultsAndSave(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	got, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Settings{DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, DefaultBlockAds: true,
		RecordingRetentionDays: 7, RecordingCapMiB: 2048, CaptureCapMiB: 1024}); got != want {
		t.Fatalf("defaults %+v, want %+v", got, want)
	}
	if p := got.NewProfile("fresh"); p != profiles.New("fresh") {
		t.Fatalf("the defaults change new profiles: %+v", p)
	}

	set := Settings{DefaultPolicy: profiles.PolicySignIn, DefaultAutoStop: 0, DefaultProxy: "socks5://u:p@proxy.example:1080", RAMLimitPercent: 50, DefaultBlockAds: false}
	if err := s.Save(ctx, set); err != nil {
		t.Fatal(err)
	}
	if got, err = s.Get(ctx); err != nil || got != set {
		t.Fatalf("saved %+v, got %+v, %v", set, got, err)
	}
	p := got.NewProfile("work")
	if p.Name != "work" || p.HandoffPolicy != profiles.PolicySignIn || p.AutoStop != 0 || p.Proxy != set.DefaultProxy || p.Width != 1440 || p.BlockAds {
		t.Fatalf("NewProfile = %+v", p)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSaveRefusesBadSettings(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	good := Settings{DefaultPolicy: profiles.PolicyLink, DefaultAutoStop: 30 * time.Minute}
	if err := s.Save(ctx, good); err != nil {
		t.Fatal(err)
	}
	const secret = "hunter2-secret"
	for name, set := range map[string]Settings{
		"policy":       {DefaultPolicy: "nobody", DefaultAutoStop: 15 * time.Minute},
		"auto-stop":    {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 7 * time.Minute},
		"ram":          {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, RAMLimitPercent: 101},
		"negative":     {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, RAMLimitPercent: -1},
		"retention":    {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, RecordingRetentionDays: 91},
		"no days":      {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, RecordingRetentionDays: -1},
		"rec cap":      {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, RecordingCapMiB: 63},
		"huge cap":     {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, RecordingCapMiB: 1<<20 + 1},
		"cap small":    {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, CaptureCapMiB: 63},
		"cap negative": {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, CaptureCapMiB: -1},
		"cap huge":     {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, CaptureCapMiB: 1<<20 + 1},
		"scheme":       {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, DefaultProxy: "ftp://u:" + secret + "@corp-proxy.test:21"},
		"no port":      {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, DefaultProxy: "http://u:" + secret + "@corp-proxy.test"},
		"path":         {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, DefaultProxy: "http://u:" + secret + "@corp-proxy.test:80/x"},
		"garbage":      {DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, DefaultProxy: "http://u:" + secret + "@[::1"},
	} {
		err := s.Save(ctx, set)
		if err == nil {
			t.Errorf("%s: saved %+v", name, set)
			continue
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "corp-proxy") {
			t.Errorf("%s: the error echoes the proxy: %v", name, err)
		}
	}
	if got, err := s.Get(ctx); err != nil || got != good {
		t.Fatalf("a refused save changed the settings to %+v, %v", got, err)
	}
}

func TestRecordingLimits(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	got, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l := got.RecordingLimits(); l.Retention != 7*24*time.Hour || l.Cap != 2<<30 || l.KeepFree != 1<<30 {
		t.Fatalf("default limits %+v, want 7 days, 2 GiB, 1 GiB free", l)
	}
	got.RecordingRetentionDays, got.RecordingCapMiB = 90, 64
	if err := s.Save(ctx, got); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.Get(ctx); again.RecordingLimits().Retention != 90*24*time.Hour || again.RecordingLimits().Cap != 64<<20 {
		t.Fatalf("saved limits %+v", again.RecordingLimits())
	}
}

func TestCaptureLimits(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	got, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l := got.CaptureLimits(); l.Cap != 1<<30 || l.KeepFree != 1<<30 || l.Retention != 24*time.Hour {
		t.Fatalf("default capture limits %+v, want 1 GiB cap, 1 GiB free, 24h retention", l)
	}
	// A zero CaptureCapMiB resolves to the default without mutating recordings.
	if l := (Settings{}).CaptureLimits(); l.Cap != 1<<30 || l.KeepFree != 1<<30 || l.Retention != 24*time.Hour {
		t.Fatalf("zero-value capture limits %+v", l)
	}

	// Changing capture space leaves recording space untouched.
	got.CaptureCapMiB = 512
	if err := s.Save(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l := again.CaptureLimits(); l.Cap != 512<<20 || l.KeepFree != 1<<30 || l.Retention != 24*time.Hour {
		t.Fatalf("saved capture limits %+v", l)
	}
	if rl := again.RecordingLimits(); rl.Cap != 2<<30 || rl.Retention != 7*24*time.Hour {
		t.Fatalf("changing capture space changed recording limits: %+v", rl)
	}

	// Changing recording space leaves capture space untouched.
	again.RecordingRetentionDays, again.RecordingCapMiB = 30, 4096
	if err := s.Save(ctx, again); err != nil {
		t.Fatal(err)
	}
	final, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if final.CaptureCapMiB != 512 || final.CaptureLimits().Cap != 512<<20 {
		t.Fatalf("changing recording space changed capture limits: %+v", final.CaptureLimits())
	}
	if rl := final.RecordingLimits(); rl.Cap != 4096<<20 || rl.Retention != 30*24*time.Hour {
		t.Fatalf("saved recording limits %+v", rl)
	}
}

// TestStickyDefaultProxy: a default proxy holding {sticky} saves, and
// every profile made from it keeps the template and gets a token of its
// own, so each has its own exit.
func TestStickyDefaultProxy(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	set := Settings{DefaultPolicy: profiles.PolicyPIN, DefaultAutoStop: 15 * time.Minute, DefaultProxy: "http://pier-{sticky}:pw@proxy.example:8080"}
	if err := s.Save(ctx, set); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx)
	if err != nil || got.DefaultProxy != set.DefaultProxy {
		t.Fatalf("saved %q, got %q, %v", set.DefaultProxy, got.DefaultProxy, err)
	}
	ps := profiles.NewStore(s.db)
	var made []profiles.Profile
	for _, name := range []string{"bank", "shop"} {
		p, err := ps.Create(ctx, got.NewProfile(name))
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, p)
	}
	if made[0].Proxy != set.DefaultProxy || made[1].Proxy != set.DefaultProxy {
		t.Fatalf("the profiles' proxies are %q and %q, want the template", made[0].Proxy, made[1].Proxy)
	}
	if made[0].StickyToken == "" || made[0].StickyToken == made[1].StickyToken {
		t.Fatalf("tokens %q and %q, want two different ones", made[0].StickyToken, made[1].StickyToken)
	}
}
