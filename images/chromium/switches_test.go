package chromium

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestSwitchListMatchesFlags ties the Dockerfile's build-time switch list to
// chromiumArgs. Chromium ignores a switch it doesn't know without a word, so
// the build checks each listed one is in the binary; a switch passed but not
// listed, or misspelt, would go unchecked.
func TestSwitchListMatchesFlags(t *testing.T) {
	dockerfile, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	flags, err := os.ReadFile("entrypoint/flags.go")
	if err != nil {
		t.Fatal(err)
	}

	// The list: `for sw in a b \` and its continuation lines, up to `; do`.
	m := regexp.MustCompile(`(?s)for sw in (.*?); do`).FindSubmatch(dockerfile)
	if m == nil {
		t.Fatal("no `for sw in …; do` switch list in the Dockerfile")
	}
	listed := strings.Fields(strings.ReplaceAll(string(m[1]), `\`, " "))

	// Every "--switch" literal in chromiumArgs.
	body := regexp.MustCompile(`(?s)func chromiumArgs\(.*?\n}\n`).Find(flags)
	if body == nil {
		t.Fatal("no chromiumArgs in flags.go")
	}
	var passed []string
	for _, sw := range regexp.MustCompile(`"--([a-z0-9-]+)`).FindAllSubmatch(body, -1) {
		if s := string(sw[1]); !slices.Contains(passed, s) {
			passed = append(passed, s)
		}
	}
	if len(passed) < 10 {
		t.Fatalf("found only %v in chromiumArgs; is the pattern stale?", passed)
	}

	for _, sw := range passed {
		if !slices.Contains(listed, sw) {
			t.Errorf("chromiumArgs passes --%s, which the Dockerfile's switch list doesn't check", sw)
		}
	}
	for _, sw := range listed {
		if !slices.Contains(passed, sw) {
			t.Errorf("the Dockerfile's switch list checks --%s, which chromiumArgs no longer passes", sw)
		}
	}

	// The features chromiumArgs turns off (disabledFeatures) and turns on
	// (enabledFeatures) together match the Dockerfile's `for feature in …; do`
	// list. The list names each as the binary stores it, which for some is
	// "kName".
	m = regexp.MustCompile(`(?s)for feature in (.*?); do`).FindSubmatch(dockerfile)
	if m == nil {
		t.Fatal("no `for feature in …; do` feature list in the Dockerfile")
	}
	var checked []string
	for _, f := range strings.Fields(strings.ReplaceAll(string(m[1]), `\`, " ")) {
		if len(f) > 1 && f[0] == 'k' && f[1] >= 'A' && f[1] <= 'Z' {
			f = f[1:]
		}
		checked = append(checked, f)
	}
	parseFeatures := func(varName string) []string {
		list := regexp.MustCompile(`(?s)var ` + varName + ` = \[\]string\{(.*?)\n}`).FindSubmatch(flags)
		if list == nil {
			t.Fatalf("no %s in flags.go", varName)
		}
		var out []string
		for _, f := range regexp.MustCompile(`(?m)^\s*"([A-Za-z0-9]+)",`).FindAllSubmatch(list[1], -1) {
			out = append(out, string(f[1]))
		}
		if len(out) == 0 {
			t.Fatalf("found no feature in %s; is the pattern stale?", varName)
		}
		return out
	}
	want := append(parseFeatures("disabledFeatures"), parseFeatures("enabledFeatures")...)
	if !slices.Equal(checked, want) {
		t.Errorf("the Dockerfile checks the features %v, chromiumArgs configures %v", checked, want)
	}
}
