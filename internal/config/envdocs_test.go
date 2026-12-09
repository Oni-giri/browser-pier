package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var envVarLitRE = regexp.MustCompile(`^BROWSERPIER_[A-Z0-9_]+$`)

// TestEnvVarsDocumentedInDeployREADME verifies every BROWSERPIER_* env var read
// by internal/config appears as a whole identifier in deploy/README.md.
func TestEnvVarsDocumentedInDeployREADME(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var vars []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if envVarLitRE.MatchString(s) && !slices.Contains(vars, s) {
				vars = append(vars, s)
			}
			return true
		})
	}
	if len(vars) == 0 {
		t.Fatal("found no BROWSERPIER_* literals in internal/config")
	}
	readme, err := os.ReadFile(filepath.Join("..", "..", "deploy", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(readme)
	for _, v := range vars {
		wordRE := regexp.MustCompile(`\b` + regexp.QuoteMeta(v) + `\b`)
		if !wordRE.MatchString(text) {
			t.Errorf("deploy/README.md does not document %s", v)
		}
	}
}
