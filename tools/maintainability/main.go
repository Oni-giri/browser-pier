package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ToolVersions captures local toolchain versions for report reproducibility.
type ToolVersions struct {
	Go           string `json:"go"`
	GolangciLint string `json:"golangci_lint"`
}

// Report is the top-level structured maintainability report.
type Report struct {
	Tools    ToolVersions `json:"tools"`
	Options  Options      `json:"options"`
	Root     string       `json:"root"`
	Target   string       `json:"target"`
	Analysis *Analysis    `json:"analysis"`
	Deps     *DepReport   `json:"deps,omitempty"`
	Diff     *DiffReport  `json:"diff,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
}

func main() {
	failOnError, err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		_, _ = fmt.Fprintf(os.Stderr, "maintainability (advisory): %v\n", err)
		if failOnError {
			os.Exit(1)
		}
	}
}

func run(args []string, stdout, stderr io.Writer) (bool, error) {
	defaults := DefaultOptions()

	fs := flag.NewFlagSet("maintainability", flag.ContinueOnError)
	fs.SetOutput(stderr)

	rootDir := fs.String("root", ".", "repository root directory to analyze")
	baseRef := fs.String("base", "", "optional git ref for baseline-vs-current diff")
	headRef := fs.String("head", "", "optional git ref for target snapshot (default: working tree)")
	format := fs.String("format", "md", "output format: md or json")
	top := fs.Int("top", defaults.Top, "maximum rows per hotspot table")
	maxFuncLines := fs.Int("max-func-lines", defaults.MaxFuncLines, "advisory threshold for large functions")
	maxComplexity := fs.Int("max-complexity", defaults.MaxComplexity, "advisory threshold for cyclomatic complexity")
	minDupTokens := fs.Int("min-dup-tokens", defaults.MinDupTokens, "minimum normalized AST tokens for duplicate blocks")
	minDupLines := fs.Int("min-dup-lines", defaults.MinDupLines, "minimum source lines per side for duplicate blocks")
	includeDeps := fs.Bool("deps", true, "collect internal package fan-in/fan-out via go list")
	includeCover := fs.Bool("cover", false, "run go test -cover for changed packages (requires -base)")
	failOnError := fs.Bool("fail-on-error", false, "exit non-zero on runtime errors (default false keeps advisory runs non-blocking)")

	if err := fs.Parse(args); err != nil {
		return *failOnError, err
	}

	if *format != "md" && *format != "json" {
		return *failOnError, fmt.Errorf("unsupported -format %q (want md or json)", *format)
	}

	absRoot, err := filepath.Abs(*rootDir)
	if err != nil {
		return *failOnError, fmt.Errorf("resolve root %q: %w", *rootDir, err)
	}

	opts := Options{
		MaxFuncLines:  max(1, *maxFuncLines),
		MaxComplexity: max(1, *maxComplexity),
		MinDupTokens:  max(1, *minDupTokens),
		MinDupLines:   max(1, *minDupLines),
		Top:           max(1, *top),
	}

	rep := &Report{
		Tools:   detectToolVersions(),
		Options: opts,
		Root:    absRoot,
		Target:  "working tree",
	}

	// Load current/target Go sources.
	var currSources []SourceFile
	var headSHA string
	if *headRef != "" {
		sha, err := gitResolveCommit(absRoot, *headRef)
		if err != nil {
			return *failOnError, err
		}
		headSHA = sha
		rep.Target = fmt.Sprintf("%s (%s)", *headRef, headSHA)
		currSources, err = LoadGoFilesFromGit(absRoot, *headRef)
		if err != nil {
			return *failOnError, err
		}
	} else {
		if sha, err := gitResolveCommit(absRoot, "HEAD"); err == nil {
			headSHA = sha
			rep.Target = fmt.Sprintf("working tree (HEAD %s)", headSHA)
		}
		currSources, err = LoadWorkingTreeGoFiles(absRoot)
		if err != nil {
			return *failOnError, err
		}
	}

	rep.Analysis = AnalyzeFiles(currSources, opts)
	if n := rep.Analysis.SampledDupBuckets; n > 0 {
		rep.Warnings = append(rep.Warnings, dupSamplingWarning("current", n))
	}

	if *includeDeps {
		if *headRef != "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("internal dependency summary skipped when -head %q is set (go list inspects the working tree, not that git ref)", *headRef))
		} else {
			deps, err := collectInternalDeps(absRoot)
			if err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("internal dependency summary skipped: %v", err))
			} else {
				rep.Deps = deps
			}
		}
	}

	if *baseRef != "" {
		baseSHA, err := gitResolveCommit(absRoot, *baseRef)
		if err != nil {
			return *failOnError, err
		}
		baseSources, err := LoadGoFilesFromGit(absRoot, *baseRef)
		if err != nil {
			return *failOnError, err
		}
		changed, err := ListChangedGoFiles(absRoot, *baseRef, *headRef)
		if err != nil {
			return *failOnError, err
		}
		baseAnalysis := AnalyzeFiles(baseSources, opts)
		if n := baseAnalysis.SampledDupBuckets; n > 0 {
			rep.Warnings = append(rep.Warnings, dupSamplingWarning("baseline", n))
		}
		diff := ComputeDiff(baseAnalysis, rep.Analysis, changed, opts, rep.Deps)
		diff.BaseRef = *baseRef
		diff.BaseSHA = baseSHA
		diff.HeadRef = rep.Target
		diff.HeadSHA = headSHA

		if *includeCover {
			if *headRef != "" {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("coverage collection skipped when -head %q is set (go test -cover runs against the working tree, not that git ref)", *headRef))
			} else if pkgDirs := testablePackageDirs(diff.ChangedPackages); len(pkgDirs) > 0 {
				modPath := ""
				if rep.Deps != nil {
					modPath = rep.Deps.ModulePath
				}
				if modPath == "" {
					if mp, mpErr := collectModulePath(absRoot); mpErr != nil {
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("module path detection warning: %v", mpErr))
					} else {
						modPath = mp
					}
				}
				covMap, covErr := collectPackageCoverage(absRoot, modPath, pkgDirs)
				if covErr != nil {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("coverage collection warning: %v", covErr))
				}
				for i := range diff.ChangedPackages {
					if c, ok := covMap[diff.ChangedPackages[i].Package]; ok {
						diff.ChangedPackages[i].Coverage = c.Coverage
						diff.ChangedPackages[i].CoverageState = c.Status
					}
				}
			}
		}
		rep.Diff = diff
	} else if *includeCover {
		rep.Warnings = append(rep.Warnings, "-cover requires -base <git-ref> to scope coverage to changed packages")
	}

	if *format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return *failOnError, enc.Encode(rep)
	}
	renderMarkdown(stdout, rep)
	return *failOnError, nil
}

// testablePackageDirs returns the changed packages that still exist. Entirely
// removed packages have nothing to test; go test would fail on them.
func testablePackageDirs(pkgs []PackageDiff) []string {
	dirs := make([]string, 0, len(pkgs))
	for _, pd := range pkgs {
		if !pd.Removed {
			dirs = append(dirs, pd.Package)
		}
	}
	return dirs
}

func dupSamplingWarning(snapshot string, buckets int) string {
	return fmt.Sprintf("duplicate detection sampled %d token-window bucket(s) with more than %d occurrences in the %s snapshot: only the first occurrence in each was compared against the others, so some duplicate pairs may be missing",
		buckets, maxFullDupBucket, snapshot)
}

func detectToolVersions() ToolVersions {
	tv := ToolVersions{
		Go:           runtime.Version(),
		GolangciLint: "not installed",
	}
	if out, err := exec.Command("go", "version").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			tv.Go = s
		}
	}
	if _, err := exec.LookPath("golangci-lint"); err == nil {
		if out, err := exec.Command("golangci-lint", "--version").Output(); err == nil {
			line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
			if line != "" {
				tv.GolangciLint = line
			}
		}
	}
	return tv
}

func renderMarkdown(w io.Writer, rep *Report) {
	a := rep.Analysis
	opts := rep.Options

	writef(w, "# Go Maintainability Report (Advisory)\n\n")
	writef(w, "- **Mode:** Advisory / non-blocking (always exits 0)\n")
	writef(w, "- **Target:** `%s`\n", rep.Target)
	if rep.Diff != nil {
		writef(w, "- **Baseline:** `%s` (`%s`)\n", rep.Diff.BaseRef, rep.Diff.BaseSHA)
	}
	writef(w, "- **Toolchain:** `%s` | `golangci-lint`: `%s`\n", rep.Tools.Go, rep.Tools.GolangciLint)
	writef(w, "- **Thresholds:** large function >= `%d` lines, complex function >= `%d`, duplicate block >= `%d` normalized AST tokens and >= `%d` lines\n",
		opts.MaxFuncLines, opts.MaxComplexity, opts.MinDupTokens, opts.MinDupLines)
	writef(w, "- **Exclusions:** generated Go files (`// Code generated ... DO NOT EDIT.`, excluded: `%d`), `vendor/`, dot-directories, `node_modules/`, git-ignored files (working tree inside git)\n\n",
		len(a.ExcludedGenerated))

	if len(rep.Warnings) > 0 {
		writef(w, "## Advisory Warnings\n\n")
		for _, warn := range rep.Warnings {
			writef(w, "- %s\n", warn)
		}
		writef(w, "\n")
	}

	writef(w, "## Codebase Summary (Production vs Test)\n\n")
	writef(w, "| Metric | Production | Test |\n")
	writef(w, "| --- | ---: | ---: |\n")
	writef(w, "| Go files | %d | %d |\n", a.ProdStats.Files, a.TestStats.Files)
	writef(w, "| Total lines | %d | %d |\n", a.ProdStats.Lines, a.TestStats.Lines)
	writef(w, "| Functions / methods | %d | %d |\n", a.ProdStats.Funcs, a.TestStats.Funcs)
	writef(w, "| Functions >= %d lines | %d | %d |\n", opts.MaxFuncLines, a.ProdStats.LargeFuncs, a.TestStats.LargeFuncs)
	writef(w, "| Functions >= %d complexity | %d | %d |\n", opts.MaxComplexity, a.ProdStats.ComplexFuncs, a.TestStats.ComplexFuncs)
	writef(w, "| Largest file (lines) | %d | %d |\n", a.ProdStats.MaxFileLines, a.TestStats.MaxFileLines)
	writef(w, "| Longest function (lines) | %d | %d |\n", a.ProdStats.MaxFuncLines, a.TestStats.MaxFuncLines)
	writef(w, "| Max cyclomatic complexity | %d | %d |\n", a.ProdStats.MaxComplexity, a.TestStats.MaxComplexity)
	writef(w, "| Production duplicate pairs | %d | n/a |\n\n", len(a.Duplicates))

	if rep.Diff != nil {
		renderDiffSection(w, rep.Diff, opts)
	}

	renderProdHotspots(w, a, opts)
	renderTestHotspots(w, a, opts)

	if rep.Deps != nil && len(rep.Deps.Packages) > 0 {
		renderDepsSection(w, rep.Deps, opts.Top)
	}

	if len(a.ParseErrors) > 0 {
		writef(w, "## Parse Errors\n\n")
		for _, pe := range a.ParseErrors {
			writef(w, "- `%s`\n", pe)
		}
		writef(w, "\n")
	}

	renderFooter(w)
}

func renderDiffSection(w io.Writer, d *DiffReport, opts Options) {
	writef(w, "## Changed-Code Delta (`%s` -> `%s`)\n\n", d.BaseRef, d.HeadRef)

	writef(w, "### Overall Delta\n\n")
	writef(w, "| Metric | Scope | Baseline | Current | Delta |\n")
	writef(w, "| --- | --- | ---: | ---: | ---: |\n")
	writeDeltaRow(w, "Go files", "prod", d.BaseProd.Files, d.CurrProd.Files)
	writeDeltaRow(w, "Total lines", "prod", d.BaseProd.Lines, d.CurrProd.Lines)
	writeDeltaRow(w, "Functions", "prod", d.BaseProd.Funcs, d.CurrProd.Funcs)
	writeDeltaRow(w, fmt.Sprintf("Functions >= %d lines", opts.MaxFuncLines), "prod", d.BaseProd.LargeFuncs, d.CurrProd.LargeFuncs)
	writeDeltaRow(w, fmt.Sprintf("Functions >= %d complexity", opts.MaxComplexity), "prod", d.BaseProd.ComplexFuncs, d.CurrProd.ComplexFuncs)
	writeDeltaRow(w, "Duplicate pairs", "prod", d.BaseDuplicates, d.CurrDuplicates)
	writeDeltaRow(w, "Go files", "test", d.BaseTest.Files, d.CurrTest.Files)
	writeDeltaRow(w, "Total lines", "test", d.BaseTest.Lines, d.CurrTest.Lines)
	writeDeltaRow(w, "Functions", "test", d.BaseTest.Funcs, d.CurrTest.Funcs)
	writef(w, "\n")

	writef(w, "### Changed Files (%d)\n\n", len(d.ChangedFiles))
	if len(d.ChangedFiles) == 0 {
		writef(w, "_No non-generated Go files changed._\n\n")
	} else {
		writef(w, "| Status | Scope | File | Lines | Delta | Funcs | Max Func Lines | Max Complexity |\n")
		writef(w, "| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |\n")
		for _, cf := range d.ChangedFiles {
			scope := "prod"
			if cf.IsTest {
				scope = "test"
			}
			label := cf.Path
			if cf.OldPath != "" {
				label = cf.OldPath + " -> " + cf.Path
			}
			writef(w, "| `%s` | %s | `%s` | %d -> %d | %s | %d -> %d | %d -> %d | %d -> %d |\n",
				cf.Status, scope, label,
				cf.BaseLines, cf.CurrLines, formatSignedDelta(cf.CurrLines-cf.BaseLines),
				cf.BaseFuncs, cf.CurrFuncs,
				cf.BaseMaxFuncLines, cf.CurrMaxFuncLines,
				cf.BaseMaxComplex, cf.CurrMaxComplex)
		}
		writef(w, "\n")
	}

	writef(w, "### Changed Production Functions (%d)\n\n", len(d.ChangedFuncs))
	if len(d.ChangedFuncs) == 0 {
		writef(w, "_No production function length or complexity changes detected._\n\n")
	} else {
		limit := min(len(d.ChangedFuncs), opts.Top)
		writef(w, "| Status | Location | Function | Lines | Delta | Complexity | Delta |\n")
		writef(w, "| --- | --- | --- | ---: | ---: | ---: | ---: |\n")
		for _, fn := range d.ChangedFuncs[:limit] {
			writef(w, "| `%s` | `%s:%d` | `%s` | %d -> %d | %s | %d -> %d | %s |\n",
				fn.Status, fn.File, fn.Line, fn.Name,
				fn.BaseLines, fn.CurrLines, formatSignedDelta(fn.CurrLines-fn.BaseLines),
				fn.BaseComplexity, fn.CurrComplexity, formatSignedDelta(fn.CurrComplexity-fn.BaseComplexity))
		}
		if len(d.ChangedFuncs) > limit {
			writef(w, "\n_Showing top %d of %d changed production functions._\n", limit, len(d.ChangedFuncs))
		}
		writef(w, "\n")
	}

	writef(w, "### Changed-Code Duplication Delta\n\n")
	writef(w, "- Newly introduced duplicate pairs touching changed production files: **%d**\n", len(d.AddedDuplicates))
	writef(w, "- Resolved duplicate pairs touching changed production files: **%d**\n\n", len(d.ResolvedDuplicates))
	if len(d.AddedDuplicates) > 0 {
		writef(w, "**Added duplicate pairs:**\n\n")
		renderDuplicateTable(w, d.AddedDuplicates, opts.Top)
	}
	if len(d.ResolvedDuplicates) > 0 {
		writef(w, "**Resolved duplicate pairs:**\n\n")
		renderDuplicateTable(w, d.ResolvedDuplicates, opts.Top)
	}

	if len(d.ChangedPackages) > 0 {
		hasCov := false
		for _, p := range d.ChangedPackages {
			if p.Coverage != "" {
				hasCov = true
				break
			}
		}
		writef(w, "### Changed Packages (%d)\n\n", len(d.ChangedPackages))
		if hasCov {
			writef(w, "| Package | Changed (prod/test) | Test Files | Tests | Benchmarks | Fan-In | Fan-Out | Coverage |\n")
			writef(w, "| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
		} else {
			writef(w, "| Package | Changed (prod/test) | Test Files | Tests | Benchmarks | Fan-In | Fan-Out |\n")
			writef(w, "| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
		}
		for _, p := range d.ChangedPackages {
			fanIn, fanOut := "n/a", "n/a"
			if p.HasDepInfo {
				fanIn = fmt.Sprintf("%d", p.FanIn)
				fanOut = fmt.Sprintf("%d", p.FanOut)
			}
			label := "`" + p.Package + "`"
			if p.Removed {
				label += " (removed)"
			}
			if hasCov {
				cov := p.Coverage
				if cov == "" {
					cov = "n/a"
				}
				writef(w, "| %s | %d / %d | %d | %d | %d | %s | %s | `%s` |\n",
					label, p.ChangedProd, p.ChangedTest, p.TestFiles, p.TestFuncs, p.BenchFuncs, fanIn, fanOut, cov)
			} else {
				writef(w, "| %s | %d / %d | %d | %d | %d | %s | %s |\n",
					label, p.ChangedProd, p.ChangedTest, p.TestFiles, p.TestFuncs, p.BenchFuncs, fanIn, fanOut)
			}
		}
		writef(w, "\n")
	}
}

func renderProdHotspots(w io.Writer, a *Analysis, opts Options) {
	var prodFiles []FileMetric
	for _, f := range a.Files {
		if !f.IsTest {
			prodFiles = append(prodFiles, f)
		}
	}
	sort.Slice(prodFiles, func(i, j int) bool {
		if prodFiles[i].Lines != prodFiles[j].Lines {
			return prodFiles[i].Lines > prodFiles[j].Lines
		}
		return prodFiles[i].Path < prodFiles[j].Path
	})

	writef(w, "## Production Hotspots\n\n")

	writef(w, "### Largest Production Files (Top %d)\n\n", min(len(prodFiles), opts.Top))
	if len(prodFiles) == 0 {
		writef(w, "_No production Go files found._\n\n")
	} else {
		writef(w, "| File | Lines | Funcs | Max Func Lines | Max Complexity |\n")
		writef(w, "| --- | ---: | ---: | ---: | ---: |\n")
		for _, f := range prodFiles[:min(len(prodFiles), opts.Top)] {
			writef(w, "| `%s` | %d | %d | %d | %d |\n", f.Path, f.Lines, f.FuncCount, f.MaxFuncLines, f.MaxComplexity)
		}
		writef(w, "\n")
	}

	var prodFuncs []FuncMetric
	for _, fn := range a.Funcs {
		if !fn.IsTest {
			prodFuncs = append(prodFuncs, fn)
		}
	}

	byLines := append([]FuncMetric(nil), prodFuncs...)
	sort.Slice(byLines, func(i, j int) bool {
		if byLines[i].Lines != byLines[j].Lines {
			return byLines[i].Lines > byLines[j].Lines
		}
		return compareFuncLocation(byLines[i], byLines[j])
	})
	renderProdFuncTable(w, "Longest Production Functions", byLines, opts.Top, false)

	byComplex := append([]FuncMetric(nil), prodFuncs...)
	sort.Slice(byComplex, func(i, j int) bool {
		if byComplex[i].Complexity != byComplex[j].Complexity {
			return byComplex[i].Complexity > byComplex[j].Complexity
		}
		if byComplex[i].Lines != byComplex[j].Lines {
			return byComplex[i].Lines > byComplex[j].Lines
		}
		return compareFuncLocation(byComplex[i], byComplex[j])
	})
	renderProdFuncTable(w, "Most Complex Production Functions", byComplex, opts.Top, true)

	writef(w, "### Production Duplicated AST/Token Blocks (%d total)\n\n", len(a.Duplicates))
	if len(a.Duplicates) == 0 {
		writef(w, "_No duplicated blocks meeting thresholds found across production functions._\n\n")
	} else {
		renderDuplicateTable(w, a.Duplicates, opts.Top)
	}
}

func compareFuncLocation(a, b FuncMetric) bool {
	if a.File != b.File {
		return a.File < b.File
	}
	return a.Line < b.Line
}

func renderProdFuncTable(w io.Writer, heading string, funcs []FuncMetric, top int, complexityFirst bool) {
	limit := min(len(funcs), top)
	writef(w, "### %s (Top %d)\n\n", heading, limit)
	if len(funcs) == 0 {
		writef(w, "_No production functions found._\n\n")
		return
	}
	if complexityFirst {
		writef(w, "| Location | Function | Complexity | Lines |\n")
	} else {
		writef(w, "| Location | Function | Lines | Complexity |\n")
	}
	writef(w, "| --- | --- | ---: | ---: |\n")
	for _, fn := range funcs[:limit] {
		if complexityFirst {
			writef(w, "| `%s:%d` | `%s` | %d | %d |\n", fn.File, fn.Line, fn.Name, fn.Complexity, fn.Lines)
		} else {
			writef(w, "| `%s:%d` | `%s` | %d | %d |\n", fn.File, fn.Line, fn.Name, fn.Lines, fn.Complexity)
		}
	}
	writef(w, "\n")
}

func renderDuplicateTable(w io.Writer, dups []DuplicatePair, limit int) {
	n := min(len(dups), limit)
	writef(w, "| Location A | Function A | Location B | Function B | Tokens | Lines |\n")
	writef(w, "| --- | --- | --- | --- | ---: | ---: |\n")
	for _, d := range dups[:n] {
		writef(w, "| `%s:%d-%d` | `%s` | `%s:%d-%d` | `%s` | %d | %d / %d |\n",
			d.FileA, d.StartLineA, d.EndLineA, d.FuncA,
			d.FileB, d.StartLineB, d.EndLineB, d.FuncB,
			d.Tokens, d.LinesA, d.LinesB)
	}
	if len(dups) > n {
		writef(w, "\n_Showing top %d of %d duplicate pairs._\n", n, len(dups))
	}
	writef(w, "\n")
}

func renderTestHotspots(w io.Writer, a *Analysis, opts Options) {
	var testFiles []FileMetric
	for _, f := range a.Files {
		if f.IsTest {
			testFiles = append(testFiles, f)
		}
	}
	if len(testFiles) == 0 {
		return
	}
	sort.Slice(testFiles, func(i, j int) bool {
		if testFiles[i].Lines != testFiles[j].Lines {
			return testFiles[i].Lines > testFiles[j].Lines
		}
		return testFiles[i].Path < testFiles[j].Path
	})

	limit := min(len(testFiles), min(opts.Top, 10))
	writef(w, "## Test Code Summary (Tracked Separately)\n\n")
	writef(w, "### Largest Test Files (Top %d)\n\n", limit)
	writef(w, "| File | Lines | Tests | Benchmarks | Max Func Lines | Max Complexity |\n")
	writef(w, "| --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, f := range testFiles[:limit] {
		writef(w, "| `%s` | %d | %d | %d | %d | %d |\n", f.Path, f.Lines, f.TestFuncs, f.BenchFuncs, f.MaxFuncLines, f.MaxComplexity)
	}
	writef(w, "\n")
}

func renderDepsSection(w io.Writer, deps *DepReport, top int) {
	writef(w, "## Internal Package Dependencies (`%s`)\n\n", deps.ModulePath)

	byFanIn := append([]PackageDep(nil), deps.Packages...)
	sort.Slice(byFanIn, func(i, j int) bool {
		if byFanIn[i].FanIn != byFanIn[j].FanIn {
			return byFanIn[i].FanIn > byFanIn[j].FanIn
		}
		if byFanIn[i].FanOut != byFanIn[j].FanOut {
			return byFanIn[i].FanOut > byFanIn[j].FanOut
		}
		return byFanIn[i].Package < byFanIn[j].Package
	})

	byFanOut := append([]PackageDep(nil), deps.Packages...)
	sort.Slice(byFanOut, func(i, j int) bool {
		if byFanOut[i].FanOut != byFanOut[j].FanOut {
			return byFanOut[i].FanOut > byFanOut[j].FanOut
		}
		if byFanOut[i].FanIn != byFanOut[j].FanIn {
			return byFanOut[i].FanIn > byFanOut[j].FanIn
		}
		return byFanOut[i].Package < byFanOut[j].Package
	})

	limit := min(len(deps.Packages), min(top, 10))
	writef(w, "### Highest Internal Fan-In (Most Depended-On Packages)\n\n")
	writef(w, "| Package | Fan-In | Fan-Out |\n")
	writef(w, "| --- | ---: | ---: |\n")
	for _, p := range byFanIn[:limit] {
		writef(w, "| `%s` | %d | %d |\n", p.Package, p.FanIn, p.FanOut)
	}
	writef(w, "\n")

	writef(w, "### Highest Internal Fan-Out (Most Internal Imports)\n\n")
	writef(w, "| Package | Fan-Out | Fan-In |\n")
	writef(w, "| --- | ---: | ---: |\n")
	for _, p := range byFanOut[:limit] {
		writef(w, "| `%s` | %d | %d |\n", p.Package, p.FanOut, p.FanIn)
	}
	writef(w, "\n")
}

func renderFooter(w io.Writer) {
	writef(w, "## Known False-Positive Patterns & Advisory Notes\n\n")
	writef(w, "- **Advisory only:** Metrics are intended to highlight trends on changed code and guide deliberate simplification, not to force mechanical edits across stable code.\n")
	writef(w, "- **Cyclomatic complexity:** Flat `switch` dispatchers, CLI/config flag parsers, and protocol/error mapping functions often have high branch counts while remaining easy to read.\n")
	writef(w, "- **Function length:** Declarative route registration, option wiring, and structured setup routines can exceed line thresholds without hiding deep control flow.\n")
	writef(w, "- **Normalized AST duplication:** Repeated validation guards, short HTTP handler prologues, or symmetrical client/server wiring may match structurally even when keeping them explicit is clearer than introducing a shared abstraction.\n")
	writef(w, "- **Test code separation:** Test files (`*_test.go`) are reported separately from production metrics; long table-driven tests and thorough scenario fixtures are expected and excluded from production duplication checks.\n")
}

func writeDeltaRow(w io.Writer, label, scope string, base, curr int) {
	writef(w, "| %s | %s | %d | %d | %s |\n", label, scope, base, curr, formatSignedDelta(curr-base))
}

func formatSignedDelta(d int) string {
	if d > 0 {
		return fmt.Sprintf("+%d", d)
	}
	return fmt.Sprintf("%d", d)
}

func writef(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
