package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"sort"
	"strings"
)

// PackageDep summarizes internal dependency fan-in and fan-out for one package.
type PackageDep struct {
	Package string `json:"package"`
	FanIn   int    `json:"fan_in"`
	FanOut  int    `json:"fan_out"`
}

// DepReport holds the internal package dependency graph summary.
type DepReport struct {
	ModulePath string       `json:"module_path"`
	Packages   []PackageDep `json:"packages"`
}

// PackageCoverage summarizes go test -cover results for a package.
type PackageCoverage struct {
	Package  string `json:"package"`
	Status   string `json:"status"`
	Coverage string `json:"coverage"`
}

type goListPackage struct {
	ImportPath string   `json:"ImportPath"`
	Imports    []string `json:"Imports"`
	Module     *struct {
		Path string `json:"Path"`
	} `json:"Module"`
}

func collectInternalDeps(rootDir string) (*DepReport, error) {
	cmd := exec.Command("go", "list", "-json", "./...") //nolint:gosec // fixed go list invocation
	cmd.Dir = rootDir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("go list -json ./...: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("go list -json ./...: %w", err)
	}
	return parseGoListDeps(bytes.NewReader(out))
}

func parseGoListDeps(r io.Reader) (*DepReport, error) {
	dec := json.NewDecoder(r)
	var pkgs []goListPackage
	var modPath string

	for {
		var p goListPackage
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		if modPath == "" && p.Module != nil && p.Module.Path != "" {
			modPath = p.Module.Path
		}
		pkgs = append(pkgs, p)
	}

	if modPath == "" {
		return &DepReport{}, nil
	}
	prefix := modPath + "/"

	inModule := make(map[string]struct{}, len(pkgs))
	for _, p := range pkgs {
		if p.ImportPath == modPath || strings.HasPrefix(p.ImportPath, prefix) {
			rel := trimModulePrefix(p.ImportPath, modPath)
			if !strings.HasPrefix(rel, "vendor/") && rel != "vendor" {
				inModule[rel] = struct{}{}
			}
		}
	}

	fanIn := make(map[string]int, len(inModule))
	fanOut := make(map[string]int, len(inModule))

	for _, p := range pkgs {
		rel := trimModulePrefix(p.ImportPath, modPath)
		if _, ok := inModule[rel]; !ok {
			continue
		}
		seen := make(map[string]struct{})
		for _, imp := range p.Imports {
			if imp != modPath && !strings.HasPrefix(imp, prefix) {
				continue
			}
			impRel := trimModulePrefix(imp, modPath)
			if impRel == rel {
				continue
			}
			if _, ok := seen[impRel]; ok {
				continue
			}
			seen[impRel] = struct{}{}
			fanOut[rel]++
			fanIn[impRel]++
		}
	}

	report := &DepReport{
		ModulePath: modPath,
		Packages:   make([]PackageDep, 0, len(inModule)),
	}
	for pkg := range inModule {
		report.Packages = append(report.Packages, PackageDep{
			Package: pkg,
			FanIn:   fanIn[pkg],
			FanOut:  fanOut[pkg],
		})
	}
	sort.Slice(report.Packages, func(i, j int) bool {
		return report.Packages[i].Package < report.Packages[j].Package
	})
	return report, nil
}

func trimModulePrefix(importPath, modPath string) string {
	if importPath == modPath {
		return "."
	}
	return strings.TrimPrefix(importPath, modPath+"/")
}

func collectModulePath(rootDir string) (string, error) {
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Path}}") //nolint:gosec // fixed go list invocation
	cmd.Dir = rootDir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("go list -m: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("go list -m: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// collectPackageCoverage runs `go test -cover` for the given repo-relative package dirs.
// In advisory mode, test failures are captured in the returned map rather than failing the run,
// while build or invocation errors that omit any requested package are returned alongside parsed results.
func collectPackageCoverage(rootDir, modPath string, pkgDirs []string) (map[string]PackageCoverage, error) {
	if len(pkgDirs) == 0 {
		return nil, nil
	}
	args := []string{"test", "-cover"}
	var requested []string
	for _, dir := range pkgDirs {
		clean := path.Clean(dir)
		if strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "-") || strings.HasPrefix(clean, "/") {
			continue
		}
		requested = append(requested, clean)
		if clean == "." {
			args = append(args, ".")
		} else {
			args = append(args, "./"+clean)
		}
	}
	if len(requested) == 0 {
		return nil, nil
	}

	cmd := exec.Command("go", args...) //nolint:gosec // validated repo-relative package patterns
	cmd.Dir = rootDir
	out, err := cmd.CombinedOutput()
	parsed := parseGoTestCover(string(out), modPath)
	if err != nil {
		missing := false
		for _, pkg := range requested {
			if _, ok := parsed[pkg]; !ok {
				missing = true
				break
			}
		}
		if len(parsed) == 0 || missing {
			return parsed, fmt.Errorf("go test -cover: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return parsed, nil
}

func parseGoTestCover(output, modPath string) map[string]PackageCoverage {
	res := make(map[string]PackageCoverage)
	sc := bufio.NewScanner(strings.NewReader(output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		status := fields[0]
		if status != "ok" && status != "FAIL" && status != "?" {
			continue
		}
		pkg := trimModulePrefix(fields[1], modPath)
		cov := "n/a"
		switch {
		case strings.Contains(line, "[no test files]"):
			cov = "no test files"
		case strings.Contains(line, "[no tests to run]"):
			cov = "no tests to run"
		case status == "FAIL":
			cov = "test failed"
		default:
			if idx := strings.Index(line, "coverage:"); idx >= 0 {
				rest := strings.TrimSpace(line[idx+len("coverage:"):])
				if f := strings.Fields(rest); len(f) > 0 {
					cov = f[0]
				}
			}
		}
		res[pkg] = PackageCoverage{
			Package:  pkg,
			Status:   status,
			Coverage: cov,
		}
	}
	return res
}
