package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var envVarLitRE = regexp.MustCompile(`^BROWSERPIER_[A-Z0-9_]+$`)

// TestEnvVarsDocumentedInDeployREADME verifies every BROWSERPIER_* env var read
// by internal/config appears in deploy/README.md.
func TestEnvVarsDocumentedInDeployREADME(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "config.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var vars []string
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
	if len(vars) == 0 {
		t.Fatal("found no BROWSERPIER_* literals in config.go")
	}
	readme, err := os.ReadFile("../../deploy/README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(readme)
	for _, v := range vars {
		if !strings.Contains(text, v) {
			t.Errorf("deploy/README.md does not document %s", v)
		}
	}
}
