//go:build docker && measure

package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMeasureWatchCost is PROJ-214's cost (go test -tags 'docker measure'
// -run TestMeasureWatchCost -v ./internal/api/; MEASURE_SECONDS sets how
// long each case runs, 60 s by default): what a
// 5 s timer with screenshots and a still watch on a whole 1280x800 screen
// cost the container and this process (the orchestrator's code, with the
// test's polls), against the same browser without them.
func TestMeasureWatchCost(t *testing.T) {
	secs := 60
	if n, err := strconv.Atoi(os.Getenv("MEASURE_SECONDS")); err == nil && n > 0 {
		secs = n
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><title>Still</title><h1>A page that doesn't move</h1>`+strings.Repeat("<p>Lorem ipsum dolor sit amet, consectetur adipiscing elit.</p>", 15))
	})
	url := serveSite(t, mux) + "/page"
	a := newRealAPI(t)
	name := fmt.Sprintf("wm%d", time.Now().UnixNano()%1e9)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "browserpier-"+name).Run() })
	if code := a.do(http.MethodPost, "/api/profiles", fmt.Sprintf(`{"name": %q, "default_mode": "visual", "screen": {"width": 1280, "height": 800}}`, name), nil); code != http.StatusCreated {
		t.Fatalf("create profile: %d", code)
	}
	a.allowLocalNetwork(t, name)
	var s sessionJSON
	if code := a.do(http.MethodPost, "/api/sessions", fmt.Sprintf(`{"profile": %q}`, name), &s); code != http.StatusCreated {
		t.Fatalf("start: %d", code)
	}
	a.openVisually(t, s.ID, url)
	time.Sleep(10 * time.Second)
	var after uint64 // what each case reads after: the last one's events aren't its
	for _, c := range []struct {
		name    string
		watches []string
	}{
		{"no watch", nil},
		{"timer, 5 s with screenshots", []string{`{"kind": "timer", "every_s": 5, "screenshot": true}`}},
		{"still, every 2 s", []string{`{"kind": "still", "for_s": 3600, "screenshot": true}`}},
		{"still, every 1 s", []string{`{"kind": "still", "for_s": 3600, "interval_s": 1}`}},
		{"both", []string{`{"kind": "timer", "every_s": 5, "screenshot": true}`, `{"kind": "still", "for_s": 3600}`}},
		{"no watch, again", nil},
	} {
		var ids []string
		for _, body := range c.watches {
			ids = append(ids, a.setWatch(t, s.ID, body).ID)
		}
		time.Sleep(3 * time.Second)
		cpu0, self0, start := containerCPU(t, name), selfCPU(t), time.Now()
		var mem int64
		n := 0
		// The memory is read in the container, which costs it CPU: at the
		// same times in every case, however often its polls end.
		next := start
		for time.Since(start) < time.Duration(secs)*time.Second {
			got := a.poll(t, s.ID, after, 5)
			after, n = got.Cursor, n+len(got.Events)
			if !time.Now().Before(next) {
				mem = max(mem, containerMemory(t, name))
				next = next.Add(10 * time.Second)
			}
		}
		took := time.Since(start)
		pc := func(d time.Duration) float64 { return 100 * d.Seconds() / took.Seconds() }
		t.Logf("MEASURE %s: container %.2f%% of a core, %.1f MB at most; orchestrator %.2f%%, %.1f MB resident; %d events in %s",
			c.name, pc(containerCPU(t, name)-cpu0), float64(mem)/1e6, pc(selfCPU(t)-self0), float64(selfRSS(t))/1e6, n, took.Round(time.Second))
		for _, id := range ids {
			a.do(http.MethodDelete, "/api/sessions/"+s.ID+"/watches/"+id, "", nil)
		}
	}
}

func dockerSh(t *testing.T, name, script string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", "browserpier-"+name, "sh", "-c", script).Output()
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return strings.TrimSpace(string(out))
}

// containerCPU is the CPU time the container has used, from its cgroup.
func containerCPU(t *testing.T, name string) time.Duration {
	t.Helper()
	for _, l := range strings.Split(dockerSh(t, name, "cat /sys/fs/cgroup/cpu.stat"), "\n") {
		if v, ok := strings.CutPrefix(l, "usage_usec "); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			return time.Duration(n) * time.Microsecond
		}
	}
	t.Fatal("no usage_usec")
	return 0
}

// containerMemory is what the container uses, less its inactive file
// cache, as the RAM limit counts it.
func containerMemory(t *testing.T, name string) int64 {
	t.Helper()
	f := strings.Fields(dockerSh(t, name, "cat /sys/fs/cgroup/memory.current; grep '^inactive_file ' /sys/fs/cgroup/memory.stat"))
	if len(f) != 3 {
		t.Fatalf("memory: %v", f)
	}
	used, _ := strconv.ParseInt(f[0], 10, 64)
	cache, _ := strconv.ParseInt(f[2], 10, 64)
	return used - cache
}

func selfCPU(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func selfRSS(t *testing.T) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		t.Fatal(err)
	}
	pages, _ := strconv.ParseInt(strings.Fields(string(b))[1], 10, 64)
	return pages * int64(os.Getpagesize())
}
