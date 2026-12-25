package mcp

import (
	"context"
	"strings"
	"testing"
)

func TestDiagnosticsRequireProfile(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.all, versions[0], nil)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	inspected := false
	for _, tool := range list.Tools {
		switch tool.Name {
		case "browser_network", "browser_console", "browser_diagnose", "browser_performance":
			count++
			if !strings.Contains(tool.Description, "DevTools") {
				t.Error(tool.Name)
			}
		case "browser_inspect":
			inspected = true
		}
	}
	if count != 4 || !inspected {
		t.Fatalf("found %d diagnostic tools, inspector present: %v", count, inspected)
	}
}
