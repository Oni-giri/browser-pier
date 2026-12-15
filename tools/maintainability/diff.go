package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// ChangedFile records a git-changed Go file path and its status.
type ChangedFile struct {
	Status  string // A, M, D, R, ?
	Path    string
	OldPath string
}

// FileDiff compares baseline and current metrics for one changed file.
type FileDiff struct {
	Status           string `json:"status"`
	Path             string `json:"path"`
	OldPath          string `json:"old_path,omitempty"`
	IsTest           bool   `json:"is_test"`
	BaseLines        int    `json:"base_lines"`
	CurrLines        int    `json:"curr_lines"`
	BaseFuncs        int    `json:"base_funcs"`
	CurrFuncs        int    `json:"curr_funcs"`
	BaseMaxFuncLines int    `json:"base_max_func_lines"`
	CurrMaxFuncLines int    `json:"curr_max_func_lines"`
	BaseMaxComplex   int    `json:"base_max_complexity"`
	CurrMaxComplex   int    `json:"curr_max_complexity"`
}

// FuncDiff compares baseline and current metrics for a production function in changed files.
type FuncDiff struct {
	Status         string `json:"status"` // added, modified, removed
	File           string `json:"file"`
	Name           string `json:"name"`
	Line           int    `json:"line"`
	BaseLines      int    `json:"base_lines"`
	CurrLines      int    `json:"curr_lines"`
	BaseComplexity int    `json:"base_complexity"`
	CurrComplexity int    `json:"curr_complexity"`
}

// PackageDiff summarizes maintainability and test/benchmark signals for a changed package.
type PackageDiff struct {
	Package       string `json:"package"`
	ChangedProd   int    `json:"changed_prod_files"`
	ChangedTest   int    `json:"changed_test_files"`
	TestFiles     int    `json:"test_files"`
	TestFuncs     int    `json:"test_funcs"`
	BenchFuncs    int    `json:"bench_funcs"`
	FanIn         int    `json:"fan_in"`
	FanOut        int    `json:"fan_out"`
	HasDepInfo    bool   `json:"has_dep_info"`
	Removed       bool   `json:"removed,omitempty"` // no Go sources remain in the current snapshot
	Coverage      string `json:"coverage,omitempty"`
	CoverageState string `json:"coverage_status,omitempty"`
}

// DiffReport holds baseline-vs-current deltas for changed code.
type DiffReport struct {
	BaseRef            string          `json:"base_ref"`
	BaseSHA            string          `json:"base_sha"`
	HeadRef            string          `json:"head_ref"`
	HeadSHA            string          `json:"head_sha,omitempty"`
	BaseProd           CodeStats       `json:"base_prod"`
	CurrProd           CodeStats       `json:"curr_prod"`
	BaseTest           CodeStats       `json:"base_test"`
	CurrTest           CodeStats       `json:"curr_test"`
	BaseDuplicates     int             `json:"base_duplicates"`
	CurrDuplicates     int             `json:"curr_duplicates"`
	ChangedFiles       []FileDiff      `json:"changed_files,omitempty"`
	ChangedFuncs       []FuncDiff      `json:"changed_funcs,omitempty"`
	AddedDuplicates    []DuplicatePair `json:"added_duplicates,omitempty"`
	ResolvedDuplicates []DuplicatePair `json:"resolved_duplicates,omitempty"`
	ChangedPackages    []PackageDiff   `json:"changed_packages,omitempty"`
}

func validateGitRef(ref string) error {
	if ref == "" {
		return errors.New("empty git ref")
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid git ref %q: must not start with '-'", ref)
	}
	if strings.ContainsAny(ref, "\x00\n\r") {
		return fmt.Errorf("invalid git ref %q", ref)
	}
	return nil
}

func gitResolveCommit(rootDir, ref string) (string, error) {
	if err := validateGitRef(ref); err != nil {
		return "", err
	}
	cmd := exec.Command("git", "-C", rootDir, "rev-parse", "--short", "--verify", ref+"^{commit}") //nolint:gosec // validated git ref
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q: %w: %s", ref, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// LoadGoFilesFromGit streams all non-excluded .go files from a git ref using `git archive`.
func LoadGoFilesFromGit(rootDir, ref string) ([]SourceFile, error) {
	if err := validateGitRef(ref); err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "-C", rootDir, "archive", "--format=tar", ref) //nolint:gosec // validated git ref
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("git archive stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start git archive %q: %w", ref, err)
	}

	var files []SourceFile
	tr := tar.NewReader(stdout)
	var readErr error
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			readErr = fmt.Errorf("read tar entry from %q: %w", ref, err)
			break
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		rel := path.Clean(filepath.ToSlash(hdr.Name))
		if shouldSkipGoPath(rel) {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			readErr = fmt.Errorf("read %s from %q: %w", rel, ref, err)
			break
		}
		files = append(files, SourceFile{Path: rel, Content: data})
	}

	// Always drain remaining stdout (e.g., tar trailing zero blocks or early errors)
	// so git archive can exit cleanly before Wait.
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, fmt.Errorf("git archive %q: %w: %s", ref, waitErr, strings.TrimSpace(stderr.String()))
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// ListChangedGoFiles returns Go files changed between baseRef and headRef (or working tree if headRef == "").
func ListChangedGoFiles(rootDir, baseRef, headRef string) ([]ChangedFile, error) {
	if err := validateGitRef(baseRef); err != nil {
		return nil, err
	}
	args := []string{"-C", rootDir, "-c", "core.quotepath=false", "diff", "--name-status", "--find-renames"}
	if headRef != "" {
		if err := validateGitRef(headRef); err != nil {
			return nil, err
		}
		args = append(args, baseRef+".."+headRef)
	} else {
		args = append(args, baseRef)
	}
	args = append(args, "--", "*.go")

	cmd := exec.Command("git", args...) //nolint:gosec // validated git refs
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --name-status: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	seen := make(map[string]struct{})
	var changed []ChangedFile

	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			continue
		}
		rawStatus := fields[0]
		status := rawStatus[:1]
		var cf ChangedFile
		if (status == "R" || status == "C") && len(fields) >= 3 {
			cf = ChangedFile{
				Status:  status,
				OldPath: path.Clean(filepath.ToSlash(fields[1])),
				Path:    path.Clean(filepath.ToSlash(fields[2])),
			}
		} else {
			cf = ChangedFile{
				Status: status,
				Path:   path.Clean(filepath.ToSlash(fields[1])),
			}
		}
		if shouldSkipGoPath(cf.Path) {
			if status == "R" && cf.OldPath != "" && !shouldSkipGoPath(cf.OldPath) {
				if _, ok := seen[cf.OldPath]; !ok {
					seen[cf.OldPath] = struct{}{}
					changed = append(changed, ChangedFile{Status: "D", Path: cf.OldPath})
				}
			}
			continue
		}
		if cf.OldPath != "" && shouldSkipGoPath(cf.OldPath) {
			cf.OldPath = ""
			cf.Status = "A"
		}
		if _, ok := seen[cf.Path]; ok {
			continue
		}
		seen[cf.Path] = struct{}{}
		changed = append(changed, cf)
	}

	// Include untracked .go files when comparing against the working tree.
	if headRef == "" {
		untracked, err := gitLsGoFiles(rootDir, "--others", "--exclude-standard")
		if err != nil {
			return nil, err
		}
		for _, p := range untracked {
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			changed = append(changed, ChangedFile{Status: "A", Path: p})
		}
	}

	sort.Slice(changed, func(i, j int) bool { return changed[i].Path < changed[j].Path })
	return changed, nil
}

// gitLsGoFiles runs `git ls-files -z <flags> -- *.go` in rootDir and returns
// cleaned, deduplicated, non-excluded paths relative to rootDir.
func gitLsGoFiles(rootDir string, flags ...string) ([]string, error) {
	args := append([]string{"-C", rootDir, "ls-files", "-z"}, flags...)
	args = append(args, "--", "*.go")
	cmd := exec.Command("git", args...) //nolint:gosec // fixed git flags
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files %s: %w: %s", strings.Join(flags, " "), err, strings.TrimSpace(stderr.String()))
	}
	seen := make(map[string]struct{})
	var paths []string
	for _, raw := range strings.Split(string(out), "\x00") {
		if raw == "" {
			continue
		}
		p := path.Clean(filepath.ToSlash(raw))
		if p == "." || shouldSkipGoPath(p) {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	return paths, nil
}

// LoadWorkingTreeGoFiles loads the working-tree Go sources under rootDir. Inside a
// git work tree it reads tracked plus untracked non-ignored files, matching the
// file set ListChangedGoFiles diffs against; otherwise it walks rootDir as a
// plain directory.
func LoadWorkingTreeGoFiles(rootDir string) ([]SourceFile, error) {
	if !isGitWorkTree(rootDir) {
		return WalkGoFiles(rootDir)
	}
	paths, err := gitLsGoFiles(rootDir, "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	return readGoFiles(rootDir, paths)
}

func isGitWorkTree(rootDir string) bool {
	out, err := exec.Command("git", "-C", rootDir, "rev-parse", "--is-inside-work-tree").Output() //nolint:gosec // fixed git invocation
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// ComputeDiff compares baseline and current Analysis snapshots across changed Go files.
func ComputeDiff(base, curr *Analysis, changed []ChangedFile, opts Options, deps *DepReport) *DiffReport {
	dr := &DiffReport{
		BaseProd:       base.ProdStats,
		CurrProd:       curr.ProdStats,
		BaseTest:       base.TestStats,
		CurrTest:       curr.TestStats,
		BaseDuplicates: len(base.Duplicates),
		CurrDuplicates: len(curr.Duplicates),
	}

	changedCurr, changedBase, renameFrom, pkgChanges := diffChangedFiles(base, curr, changed, dr)
	dr.ChangedFuncs = diffProdFuncs(base, curr, changedCurr, changedBase, renameFrom, opts)
	dr.AddedDuplicates, dr.ResolvedDuplicates = diffDuplicates(base.Duplicates, curr.Duplicates, changedCurr, changedBase, renameFrom)
	dr.ChangedPackages = buildPackageDiffs(pkgChanges, curr.PkgTests, deps, curr.sourceDirs)
	return dr
}

type pkgChangeCount struct {
	prod int
	test int
}

func diffChangedFiles(
	base, curr *Analysis,
	changed []ChangedFile,
	dr *DiffReport,
) (changedCurr, changedBase map[string]struct{}, renameFrom map[string]string, pkgChanges map[string]*pkgChangeCount) {
	baseFiles := make(map[string]FileMetric, len(base.Files))
	for _, f := range base.Files {
		baseFiles[f.Path] = f
	}
	currFiles := make(map[string]FileMetric, len(curr.Files))
	for _, f := range curr.Files {
		currFiles[f.Path] = f
	}

	changedCurr = make(map[string]struct{}, len(changed))
	changedBase = make(map[string]struct{}, len(changed))
	renameFrom = make(map[string]string)
	pkgChanges = make(map[string]*pkgChangeCount)

	for _, cf := range changed {
		bfKey := cf.Path
		if cf.OldPath != "" {
			bfKey = cf.OldPath
			renameFrom[cf.Path] = cf.OldPath
		}
		bf, hasBase := baseFiles[bfKey]
		cm, hasCurr := currFiles[cf.Path]
		if !hasBase && !hasCurr {
			continue
		}

		isTest := strings.HasSuffix(cf.Path, "_test.go")
		if hasCurr {
			changedCurr[cf.Path] = struct{}{}
		}
		if hasBase {
			changedBase[bfKey] = struct{}{}
		}

		dr.ChangedFiles = append(dr.ChangedFiles, FileDiff{
			Status:           cf.Status,
			Path:             cf.Path,
			OldPath:          cf.OldPath,
			IsTest:           isTest,
			BaseLines:        bf.Lines,
			CurrLines:        cm.Lines,
			BaseFuncs:        bf.FuncCount,
			CurrFuncs:        cm.FuncCount,
			BaseMaxFuncLines: bf.MaxFuncLines,
			CurrMaxFuncLines: cm.MaxFuncLines,
			BaseMaxComplex:   bf.MaxComplexity,
			CurrMaxComplex:   cm.MaxComplexity,
		})

		if hasCurr {
			countPkgChange(pkgChanges, cf.Path)
		}
		// Also count the baseline package so deletion-only packages and the
		// source side of cross-package renames are reported.
		if hasBase && (!hasCurr || path.Dir(bfKey) != path.Dir(cf.Path)) {
			countPkgChange(pkgChanges, bfKey)
		}
	}
	return changedCurr, changedBase, renameFrom, pkgChanges
}

func countPkgChange(pkgChanges map[string]*pkgChangeCount, filePath string) {
	pkgDir := path.Dir(filePath)
	pc := pkgChanges[pkgDir]
	if pc == nil {
		pc = &pkgChangeCount{}
		pkgChanges[pkgDir] = pc
	}
	if strings.HasSuffix(filePath, "_test.go") {
		pc.test++
	} else {
		pc.prod++
	}
}

func diffProdFuncs(
	base, curr *Analysis,
	changedCurr, changedBase map[string]struct{},
	renameFrom map[string]string,
	opts Options,
) []FuncDiff {
	baseFuncs := make(map[string]FuncMetric)
	for _, fn := range base.Funcs {
		if !fn.IsTest {
			baseFuncs[fn.Key()] = fn
		}
	}
	currFuncs := make(map[string]FuncMetric)
	for _, fn := range curr.Funcs {
		if !fn.IsTest {
			currFuncs[fn.Key()] = fn
		}
	}

	var diffs []FuncDiff
	seenBaseKeys := make(map[string]struct{})

	for _, fn := range curr.Funcs {
		if fn.IsTest {
			continue
		}
		if _, ok := changedCurr[fn.File]; !ok {
			continue
		}
		baseFile := fn.File
		if old, renamed := renameFrom[fn.File]; renamed {
			baseFile = old
		}
		baseKey := baseFile + "::" + fn.Name
		bf, existed := baseFuncs[baseKey]
		if existed {
			seenBaseKeys[baseKey] = struct{}{}
			if bf.Lines != fn.Lines || bf.Complexity != fn.Complexity {
				diffs = append(diffs, FuncDiff{
					Status:         "modified",
					File:           fn.File,
					Name:           fn.Name,
					Line:           fn.Line,
					BaseLines:      bf.Lines,
					CurrLines:      fn.Lines,
					BaseComplexity: bf.Complexity,
					CurrComplexity: fn.Complexity,
				})
			}
		} else {
			diffs = append(diffs, FuncDiff{
				Status:         "added",
				File:           fn.File,
				Name:           fn.Name,
				Line:           fn.Line,
				CurrLines:      fn.Lines,
				CurrComplexity: fn.Complexity,
			})
		}
	}

	for _, bf := range base.Funcs {
		if bf.IsTest {
			continue
		}
		if _, ok := changedBase[bf.File]; !ok {
			continue
		}
		if _, seen := seenBaseKeys[bf.Key()]; seen {
			continue
		}
		if _, stillExists := currFuncs[bf.Key()]; stillExists {
			continue
		}
		diffs = append(diffs, FuncDiff{
			Status:         "removed",
			File:           bf.File,
			Name:           bf.Name,
			Line:           bf.Line,
			BaseLines:      bf.Lines,
			BaseComplexity: bf.Complexity,
		})
	}

	sort.Slice(diffs, func(i, j int) bool {
		si := funcDiffScore(diffs[i], opts)
		sj := funcDiffScore(diffs[j], opts)
		if si != sj {
			return si > sj
		}
		if diffs[i].File != diffs[j].File {
			return diffs[i].File < diffs[j].File
		}
		return diffs[i].Line < diffs[j].Line
	})
	return diffs
}

func diffDuplicates(
	baseDups, currDups []DuplicatePair,
	changedCurr, changedBase map[string]struct{},
	renameFrom map[string]string,
) (added, resolved []DuplicatePair) {
	baseCounts := make(map[string]int, len(baseDups))
	for _, d := range baseDups {
		baseCounts[d.Signature()]++
	}
	currCounts := make(map[string]int, len(currDups))
	for _, d := range currDups {
		currCounts[normalizedDupSignature(d, renameFrom)]++
	}

	addedSeen := make(map[string]int)
	for _, d := range currDups {
		if !dupTouchesAny(d, changedCurr) {
			continue
		}
		sig := normalizedDupSignature(d, renameFrom)
		addedSeen[sig]++
		if addedSeen[sig] > baseCounts[sig] {
			added = append(added, d)
		}
	}

	resolvedSeen := make(map[string]int)
	for _, d := range baseDups {
		if !dupTouchesAny(d, changedBase) {
			continue
		}
		sig := d.Signature()
		resolvedSeen[sig]++
		if resolvedSeen[sig] > currCounts[sig] {
			resolved = append(resolved, d)
		}
	}
	return added, resolved
}

func normalizedDupSignature(d DuplicatePair, renameFrom map[string]string) string {
	fileA := d.FileA
	if old, ok := renameFrom[fileA]; ok {
		fileA = old
	}
	fileB := d.FileB
	if old, ok := renameFrom[fileB]; ok {
		fileB = old
	}
	a := fileA + "::" + d.FuncA
	b := fileB + "::" + d.FuncB
	if a > b {
		a, b = b, a
	}
	return a + " <-> " + b
}

func buildPackageDiffs(
	pkgChanges map[string]*pkgChangeCount,
	pkgTests map[string]PkgTestInfo,
	deps *DepReport,
	currDirs map[string]struct{},
) []PackageDiff {
	depMap := make(map[string]PackageDep)
	if deps != nil {
		for _, pd := range deps.Packages {
			depMap[pd.Package] = pd
		}
	}

	pkgDirs := make([]string, 0, len(pkgChanges))
	for dir := range pkgChanges {
		pkgDirs = append(pkgDirs, dir)
	}
	sort.Strings(pkgDirs)

	out := make([]PackageDiff, 0, len(pkgDirs))
	for _, dir := range pkgDirs {
		pc := pkgChanges[dir]
		ti := pkgTests[dir]
		pd := PackageDiff{
			Package:     dir,
			ChangedProd: pc.prod,
			ChangedTest: pc.test,
			TestFiles:   ti.TestFiles,
			TestFuncs:   ti.TestFuncs,
			BenchFuncs:  ti.BenchFuncs,
		}
		if d, ok := depMap[dir]; ok {
			pd.FanIn = d.FanIn
			pd.FanOut = d.FanOut
			pd.HasDepInfo = true
		}
		if currDirs != nil {
			_, exists := currDirs[dir]
			pd.Removed = !exists
		}
		out = append(out, pd)
	}
	return out
}

func dupTouchesAny(d DuplicatePair, paths map[string]struct{}) bool {
	if _, ok := paths[d.FileA]; ok {
		return true
	}
	_, ok := paths[d.FileB]
	return ok
}

func funcDiffScore(fd FuncDiff, opts Options) int {
	score := absInt(fd.CurrLines-fd.BaseLines) + absInt(fd.CurrComplexity-fd.BaseComplexity)*10
	if fd.CurrLines >= opts.MaxFuncLines || fd.BaseLines >= opts.MaxFuncLines {
		score += 1000
	}
	if fd.CurrComplexity >= opts.MaxComplexity || fd.BaseComplexity >= opts.MaxComplexity {
		score += 1000
	}
	return score
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
