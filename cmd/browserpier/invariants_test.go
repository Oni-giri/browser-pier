package main

import (
	"go/ast"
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

// TestDockerTestsCarryBuildTag ensures every *_docker_test.go file declares
// `//go:build docker` so `make test` stays fast and Docker-free.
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
		if !strings.HasSuffix(d.Name(), "_docker_test.go") {
			return nil
		}
		checked++
		b, err := os.ReadFile(path) //nolint:gosec // repo test walk
		if err != nil {
			t.Fatal(err)
		}
		first := strings.SplitN(strings.TrimLeft(string(b), "\r\n\t "), "\n", 2)[0]
		if !strings.HasPrefix(first, "//go:build ") || !strings.Contains(first, "docker") {
			t.Errorf("%s: first line %q must declare //go:build docker", path, first)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no *_docker_test.go files")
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
