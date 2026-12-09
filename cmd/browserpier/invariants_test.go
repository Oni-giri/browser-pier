package main

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..")
}

// TestDockerTestsCarryBuildTag ensures every docker_test.go and
// *_docker_test.go file requires the `docker` build tag so `make test` stays
// fast and Docker-free.
func TestDockerTestsCarryBuildTag(t *testing.T) {
	root := repoRoot(t)
	var checked int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		isDockerFile := strings.HasSuffix(d.Name(), "_docker_test.go") ||
			(d.Name() == "docker_test.go" && filepath.Base(filepath.Dir(path)) != "docker")
		if !isDockerFile {
			return nil
		}
		checked++
		b, err := os.ReadFile(path) //nolint:gosec // repo test walk
		if err != nil {
			t.Fatal(err)
		}
		first := strings.SplitN(strings.TrimLeft(string(b), "\r\n\t "), "\n", 2)[0]
		expr, err := constraint.Parse(strings.TrimRight(first, "\r"))
		if err != nil {
			t.Errorf("%s: first line %q is not a valid //go:build constraint: %v", path, first, err)
			return nil
		}
		// Must not be selected without the docker tag (rejects //go:build !docker, etc.).
		if expr.Eval(func(tag string) bool { return tag != "docker" }) {
			t.Errorf("%s: constraint %q allows building without the docker tag", path, first)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no docker test files")
	}
}

// TestNoNoSandboxInProduction guarantees --no-sandbox never appears in any
// production Go string literal or Dockerfile instruction.
func TestNoNoSandboxInProduction(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(lit.Value)
				if err == nil && strings.Contains(s, "--no-sandbox") {
					t.Errorf("%s: production string literal contains --no-sandbox", path)
				}
				return true
			})
		}
		if strings.HasPrefix(name, "Dockerfile") {
			b, err := os.ReadFile(path) //nolint:gosec // repo Dockerfile walk
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(b), "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "#") {
					continue
				}
				if strings.Contains(trimmed, "--no-sandbox") {
					t.Errorf("%s:%d: Dockerfile contains --no-sandbox", path, i+1)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
