package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"hash/fnv"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Options configures advisory thresholds and reporting limits.
type Options struct {
	MaxFuncLines  int
	MaxComplexity int
	MinDupTokens  int
	MinDupLines   int
	Top           int
}

// DefaultOptions returns sensible advisory defaults tuned to surface
// high-signal complexity, length, and duplication trends without excessive noise.
func DefaultOptions() Options {
	return Options{
		MaxFuncLines:  80,
		MaxComplexity: 15,
		MinDupTokens:  50,
		MinDupLines:   6,
		Top:           15,
	}
}

// SourceFile represents a single Go source file loaded from disk or git.
type SourceFile struct {
	Path    string
	Content []byte
}

// FileMetric holds per-file maintainability counts.
type FileMetric struct {
	Path          string `json:"path"`
	PackageDir    string `json:"package_dir"`
	PackageName   string `json:"package_name"`
	IsTest        bool   `json:"is_test"`
	Lines         int    `json:"lines"`
	FuncCount     int    `json:"func_count"`
	MaxFuncLines  int    `json:"max_func_lines"`
	MaxComplexity int    `json:"max_complexity"`
	TestFuncs     int    `json:"test_funcs"`
	BenchFuncs    int    `json:"bench_funcs"`
}

// FuncMetric holds per-function length and cyclomatic complexity data.
type FuncMetric struct {
	File       string `json:"file"`
	PackageDir string `json:"package_dir"`
	Name       string `json:"name"`
	Line       int    `json:"line"`
	EndLine    int    `json:"end_line"`
	Lines      int    `json:"lines"`
	Complexity int    `json:"complexity"`
	IsTest     bool   `json:"is_test"`
}

// Key returns a stable identifier for matching a function across revisions.
func (f FuncMetric) Key() string {
	return f.File + "::" + f.Name
}

// DuplicatePair describes two production code regions with matching normalized AST tokens.
type DuplicatePair struct {
	FileA      string `json:"file_a"`
	FuncA      string `json:"func_a"`
	StartLineA int    `json:"start_line_a"`
	EndLineA   int    `json:"end_line_a"`
	FileB      string `json:"file_b"`
	FuncB      string `json:"func_b"`
	StartLineB int    `json:"start_line_b"`
	EndLineB   int    `json:"end_line_b"`
	Tokens     int    `json:"tokens"`
	LinesA     int    `json:"lines_a"`
	LinesB     int    `json:"lines_b"`
}

// Signature returns a location-insensitive pair key for baseline vs current comparisons.
func (d DuplicatePair) Signature() string {
	a := d.FileA + "::" + d.FuncA
	b := d.FileB + "::" + d.FuncB
	if a > b {
		a, b = b, a
	}
	return a + " <-> " + b
}

// CodeStats aggregates counts separately for production and test code.
type CodeStats struct {
	Files         int `json:"files"`
	Lines         int `json:"lines"`
	Funcs         int `json:"funcs"`
	LargeFuncs    int `json:"large_funcs"`
	ComplexFuncs  int `json:"complex_funcs"`
	MaxFileLines  int `json:"max_file_lines"`
	MaxFuncLines  int `json:"max_func_lines"`
	MaxComplexity int `json:"max_complexity"`
}

// PkgTestInfo tracks test and benchmark presence per package directory.
type PkgTestInfo struct {
	TestFiles  int `json:"test_files"`
	TestFuncs  int `json:"test_funcs"`
	BenchFuncs int `json:"bench_funcs"`
}

// Analysis contains the full maintainability snapshot for a tree of Go files.
type Analysis struct {
	ProdStats         CodeStats       `json:"prod_stats"`
	TestStats         CodeStats       `json:"test_stats"`
	ExcludedGenerated []string        `json:"excluded_generated,omitempty"`
	ParseErrors       []string        `json:"parse_errors,omitempty"`
	Files             []FileMetric    `json:"files"`
	Funcs             []FuncMetric    `json:"funcs"`
	Duplicates        []DuplicatePair `json:"duplicates,omitempty"`
	// SampledDupBuckets counts token-window buckets larger than maxFullDupBucket
	// whose occurrences were only compared against the first one, so duplicate
	// pairs among the remaining occurrences may be missing.
	SampledDupBuckets int                    `json:"sampled_dup_buckets,omitempty"`
	PkgTests          map[string]PkgTestInfo `json:"pkg_tests,omitempty"`

	// sourceDirs records every directory holding a non-skipped .go source,
	// including generated and unparsable files.
	sourceDirs map[string]struct{}
}

// shouldSkipDir reports whether a directory segment should be excluded.
func shouldSkipDir(name string) bool {
	if name == "." || name == "" {
		return false
	}
	return strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules"
}

// shouldSkipGoPath reports whether a repo-relative file path should be skipped.
func shouldSkipGoPath(relPath string) bool {
	clean := path.Clean(filepath.ToSlash(relPath))
	if !strings.HasSuffix(clean, ".go") {
		return true
	}
	parts := strings.Split(clean, "/")
	for _, dir := range parts[:len(parts)-1] {
		if shouldSkipDir(dir) {
			return true
		}
	}
	base := parts[len(parts)-1]
	return strings.HasPrefix(base, ".")
}

// WalkGoFiles loads all regular non-excluded .go files under rootDir without
// following symlinks.
func WalkGoFiles(rootDir string) ([]SourceFile, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	var files []SourceFile
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if rel != "." && shouldSkipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		relSlash := path.Clean(filepath.ToSlash(rel))
		if shouldSkipGoPath(relSlash) {
			return nil
		}
		content, err := root.ReadFile(relSlash)
		if err != nil {
			return fmt.Errorf("read %s: %w", relSlash, err)
		}
		files = append(files, SourceFile{Path: relSlash, Content: content})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// readGoFiles loads the given slash-separated paths relative to rootDir.
// Paths that no longer exist (e.g. tracked but deleted in the working tree)
// and non-regular files are skipped, so symlinks are never followed.
func readGoFiles(rootDir string, relPaths []string) ([]SourceFile, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	files := make([]SourceFile, 0, len(relPaths))
	for _, rel := range relPaths {
		info, err := root.Lstat(rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		content, err := root.ReadFile(rel)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		files = append(files, SourceFile{Path: rel, Content: content})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// AnalyzeFiles parses and measures a collection of Go source files.
func AnalyzeFiles(sources []SourceFile, opts Options) *Analysis {
	out := &Analysis{
		PkgTests:   make(map[string]PkgTestInfo),
		sourceDirs: make(map[string]struct{}),
	}

	sorted := make([]SourceFile, len(sources))
	copy(sorted, sources)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })

	var prodTokens []funcTokenStream

	for _, sf := range sorted {
		relPath := path.Clean(filepath.ToSlash(sf.Path))
		if shouldSkipGoPath(relPath) {
			continue
		}
		out.sourceDirs[path.Dir(relPath)] = struct{}{}

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, relPath, sf.Content, parser.ParseComments)
		if err != nil {
			out.ParseErrors = append(out.ParseErrors, fmt.Sprintf("%s: %v", relPath, err))
			continue
		}
		if ast.IsGenerated(file) {
			out.ExcludedGenerated = append(out.ExcludedGenerated, relPath)
			continue
		}

		isTest := strings.HasSuffix(relPath, "_test.go")
		pkgDir := path.Dir(relPath)
		lines := countLines(sf.Content)

		fm := FileMetric{
			Path:        relPath,
			PackageDir:  pkgDir,
			PackageName: file.Name.Name,
			IsTest:      isTest,
			Lines:       lines,
		}

		var stats *CodeStats
		if isTest {
			stats = &out.TestStats
		} else {
			stats = &out.ProdStats
		}
		stats.Files++
		stats.Lines += lines
		if lines > stats.MaxFileLines {
			stats.MaxFileLines = lines
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			startLine := fset.Position(fn.Pos()).Line
			endLine := fset.Position(fn.End()).Line
			fnLines := endLine - startLine + 1
			if fnLines < 1 {
				fnLines = 1
			}
			cc := cyclomaticComplexity(fn)
			name := formatFuncName(fn)

			metric := FuncMetric{
				File:       relPath,
				PackageDir: pkgDir,
				Name:       name,
				Line:       startLine,
				EndLine:    endLine,
				Lines:      fnLines,
				Complexity: cc,
				IsTest:     isTest,
			}
			out.Funcs = append(out.Funcs, metric)

			fm.FuncCount++
			if fnLines > fm.MaxFuncLines {
				fm.MaxFuncLines = fnLines
			}
			if cc > fm.MaxComplexity {
				fm.MaxComplexity = cc
			}

			stats.Funcs++
			if fnLines >= opts.MaxFuncLines {
				stats.LargeFuncs++
			}
			if cc >= opts.MaxComplexity {
				stats.ComplexFuncs++
			}
			if fnLines > stats.MaxFuncLines {
				stats.MaxFuncLines = fnLines
			}
			if cc > stats.MaxComplexity {
				stats.MaxComplexity = cc
			}

			if isTest && fn.Recv == nil {
				if isTestFuncDecl(fn) {
					fm.TestFuncs++
				}
				if isBenchFuncName(fn.Name.Name) {
					fm.BenchFuncs++
				}
			}

			if !isTest && fn.Body != nil {
				toks := extractNormTokens(fset, fn.Body)
				if len(toks) >= opts.MinDupTokens {
					prodTokens = append(prodTokens, funcTokenStream{
						file:   relPath,
						name:   name,
						tokens: toks,
					})
				}
			}
		}

		if isTest {
			info := out.PkgTests[pkgDir]
			info.TestFiles++
			info.TestFuncs += fm.TestFuncs
			info.BenchFuncs += fm.BenchFuncs
			out.PkgTests[pkgDir] = info
		}

		out.Files = append(out.Files, fm)
	}

	out.Duplicates, out.SampledDupBuckets = detectDuplicates(prodTokens, opts.MinDupTokens, opts.MinDupLines)
	return out
}

func countLines(src []byte) int {
	if len(src) == 0 {
		return 0
	}
	n := bytes.Count(src, []byte{'\n'})
	if src[len(src)-1] != '\n' {
		n++
	}
	return n
}

func isTestFuncName(name string) bool {
	if !strings.HasPrefix(name, "Test") || len(name) == len("Test") {
		return name == "Test"
	}
	next := name[len("Test")]
	return next < 'a' || next > 'z'
}

// isTestFuncDecl mirrors go test discovery: TestMain(*testing.M) is the
// package test harness rather than a test, while TestMain(*testing.T) is an
// ordinary test.
func isTestFuncDecl(fn *ast.FuncDecl) bool {
	name := fn.Name.Name
	if !isTestFuncName(name) {
		return false
	}
	if name == "TestMain" {
		return hasSinglePtrParam(fn, "T")
	}
	return true
}

// hasSinglePtrParam reports whether fn has no results and exactly one
// parameter of type *typeName or *pkg.typeName (matching go test's check).
func hasSinglePtrParam(fn *ast.FuncDecl, typeName string) bool {
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		return false
	}
	params := fn.Type.Params
	if params == nil || len(params.List) != 1 || len(params.List[0].Names) > 1 {
		return false
	}
	ptr, ok := params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := ptr.X.(type) {
	case *ast.Ident:
		return x.Name == typeName
	case *ast.SelectorExpr:
		return x.Sel.Name == typeName
	}
	return false
}

func isBenchFuncName(name string) bool {
	if !strings.HasPrefix(name, "Benchmark") || len(name) == len("Benchmark") {
		return name == "Benchmark"
	}
	next := name[len("Benchmark")]
	return next < 'a' || next > 'z'
}

func formatFuncName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + formatReceiverExpr(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func formatReceiverExpr(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + formatReceiverExpr(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return formatReceiverExpr(t.X) + "[" + formatReceiverExpr(t.Index) + "]"
	case *ast.IndexListExpr:
		parts := make([]string, len(t.Indices))
		for i, idx := range t.Indices {
			parts[i] = formatReceiverExpr(idx)
		}
		return formatReceiverExpr(t.X) + "[" + strings.Join(parts, ", ") + "]"
	default:
		return "_"
	}
}

// cyclomaticComplexity computes McCabe cyclomatic complexity for a function
// declaration using the standard Go convention (base 1 + decision branches).
func cyclomaticComplexity(fn *ast.FuncDecl) int {
	cc := 1
	if fn == nil || fn.Body == nil {
		return cc
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			cc++
		case *ast.CaseClause:
			if len(node.List) > 0 {
				cc++
			}
		case *ast.CommClause:
			if node.Comm != nil {
				cc++
			}
		case *ast.BinaryExpr:
			if node.Op == token.LAND || node.Op == token.LOR {
				cc++
			}
		}
		return true
	})
	return cc
}

type normTok struct {
	sym       string
	line      int
	stmtStart bool
}

type funcTokenStream struct {
	file   string
	name   string
	tokens []normTok
}

type tokenEmitter struct {
	fset   *token.FileSet
	tokens []normTok
}

func extractNormTokens(fset *token.FileSet, body *ast.BlockStmt) []normTok {
	e := &tokenEmitter{fset: fset}
	e.emitStmtList(body.List)
	return e.tokens
}

func (e *tokenEmitter) add(sym string, pos token.Pos, stmtStart bool) {
	line := 0
	if pos.IsValid() {
		line = e.fset.Position(pos).Line
	}
	e.tokens = append(e.tokens, normTok{sym: sym, line: line, stmtStart: stmtStart})
}

func (e *tokenEmitter) emitStmtList(stmts []ast.Stmt) {
	for _, s := range stmts {
		before := len(e.tokens)
		e.emitStmt(s)
		if len(e.tokens) > before {
			e.tokens[before].stmtStart = true
		}
	}
}

func (e *tokenEmitter) emitBlock(b *ast.BlockStmt) {
	if b == nil {
		return
	}
	e.add("{", b.Lbrace, false)
	e.emitStmtList(b.List)
	e.add("}", b.Rbrace, false)
}

func (e *tokenEmitter) emitStmt(s ast.Stmt) {
	if s == nil {
		return
	}
	switch n := s.(type) {
	case *ast.BlockStmt:
		e.emitBlock(n)
	case *ast.AssignStmt:
		e.add("ASSIGN:"+n.Tok.String(), n.Pos(), false)
		for _, lhs := range n.Lhs {
			e.emitExpr(lhs)
		}
		for _, rhs := range n.Rhs {
			e.emitExpr(rhs)
		}
	case *ast.ReturnStmt:
		e.add("RETURN", n.Pos(), false)
		for _, r := range n.Results {
			e.emitExpr(r)
		}
	case *ast.ExprStmt:
		e.add("EXPR", n.Pos(), false)
		e.emitExpr(n.X)
	case *ast.IfStmt:
		e.add("IF", n.Pos(), false)
		if n.Init != nil {
			e.emitStmt(n.Init)
		}
		e.emitExpr(n.Cond)
		e.emitBlock(n.Body)
		if n.Else != nil {
			e.add("ELSE", n.Else.Pos(), false)
			e.emitStmt(n.Else)
		}
	case *ast.ForStmt:
		e.add("FOR", n.Pos(), false)
		if n.Init != nil {
			e.emitStmt(n.Init)
		}
		if n.Cond != nil {
			e.emitExpr(n.Cond)
		}
		if n.Post != nil {
			e.emitStmt(n.Post)
		}
		e.emitBlock(n.Body)
	case *ast.RangeStmt:
		e.add("RANGE:"+n.Tok.String(), n.Pos(), false)
		if n.Key != nil {
			e.emitExpr(n.Key)
		}
		if n.Value != nil {
			e.emitExpr(n.Value)
		}
		e.emitExpr(n.X)
		e.emitBlock(n.Body)
	case *ast.SwitchStmt:
		e.add("SWITCH", n.Pos(), false)
		if n.Init != nil {
			e.emitStmt(n.Init)
		}
		if n.Tag != nil {
			e.emitExpr(n.Tag)
		}
		e.emitBlock(n.Body)
	case *ast.TypeSwitchStmt:
		e.add("TYPESWITCH", n.Pos(), false)
		if n.Init != nil {
			e.emitStmt(n.Init)
		}
		e.emitStmt(n.Assign)
		e.emitBlock(n.Body)
	case *ast.CaseClause:
		if len(n.List) == 0 {
			e.add("DEFAULT", n.Pos(), false)
		} else {
			e.add("CASE", n.Pos(), false)
			for _, expr := range n.List {
				e.emitExpr(expr)
			}
		}
		e.emitStmtList(n.Body)
	case *ast.SelectStmt:
		e.add("SELECT", n.Pos(), false)
		e.emitBlock(n.Body)
	case *ast.CommClause:
		if n.Comm == nil {
			e.add("DEFAULT", n.Pos(), false)
		} else {
			e.add("COMM", n.Pos(), false)
			e.emitStmt(n.Comm)
		}
		e.emitStmtList(n.Body)
	case *ast.DeferStmt:
		e.add("DEFER", n.Pos(), false)
		e.emitExpr(n.Call)
	case *ast.GoStmt:
		e.add("GO", n.Pos(), false)
		e.emitExpr(n.Call)
	case *ast.IncDecStmt:
		e.add("INCDEC:"+n.Tok.String(), n.Pos(), false)
		e.emitExpr(n.X)
	case *ast.BranchStmt:
		e.add("BRANCH:"+n.Tok.String(), n.Pos(), false)
	case *ast.SendStmt:
		e.add("SEND", n.Pos(), false)
		e.emitExpr(n.Chan)
		e.emitExpr(n.Value)
	case *ast.DeclStmt:
		if gd, ok := n.Decl.(*ast.GenDecl); ok {
			e.add("DECL:"+gd.Tok.String(), n.Pos(), false)
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for range vs.Names {
						e.add("IDENT", vs.Pos(), false)
					}
					if vs.Type != nil {
						e.emitExpr(vs.Type)
					}
					for _, v := range vs.Values {
						e.emitExpr(v)
					}
				}
			}
		}
	case *ast.LabeledStmt:
		e.add("LABEL", n.Pos(), false)
		e.emitStmt(n.Stmt)
	}
}

func (e *tokenEmitter) emitExpr(x ast.Expr) {
	if x == nil {
		return
	}
	switch n := x.(type) {
	case *ast.Ident:
		e.add("IDENT", n.Pos(), false)
	case *ast.BasicLit:
		e.add("LIT:"+n.Kind.String(), n.Pos(), false)
	case *ast.SelectorExpr:
		e.emitExpr(n.X)
		e.add("SEL:"+n.Sel.Name, n.Sel.Pos(), false)
	case *ast.CallExpr:
		e.add("CALL", n.Pos(), false)
		e.emitExpr(n.Fun)
		for _, arg := range n.Args {
			e.emitExpr(arg)
		}
	case *ast.BinaryExpr:
		e.add("BIN:"+n.Op.String(), n.OpPos, false)
		e.emitExpr(n.X)
		e.emitExpr(n.Y)
	case *ast.UnaryExpr:
		e.add("UNARY:"+n.Op.String(), n.OpPos, false)
		e.emitExpr(n.X)
	case *ast.ParenExpr:
		e.emitExpr(n.X)
	case *ast.StarExpr:
		e.add("STAR", n.Star, false)
		e.emitExpr(n.X)
	case *ast.IndexExpr:
		e.add("INDEX", n.Lbrack, false)
		e.emitExpr(n.X)
		e.emitExpr(n.Index)
	case *ast.IndexListExpr:
		e.add("INDEXLIST", n.Lbrack, false)
		e.emitExpr(n.X)
		for _, idx := range n.Indices {
			e.emitExpr(idx)
		}
	case *ast.SliceExpr:
		e.add("SLICE", n.Lbrack, false)
		e.emitExpr(n.X)
		if n.Low != nil {
			e.emitExpr(n.Low)
		}
		if n.High != nil {
			e.emitExpr(n.High)
		}
		if n.Max != nil {
			e.emitExpr(n.Max)
		}
	case *ast.TypeAssertExpr:
		e.add("ASSERT", n.Pos(), false)
		e.emitExpr(n.X)
		if n.Type != nil {
			e.emitExpr(n.Type)
		}
	case *ast.CompositeLit:
		e.add("COMP", n.Pos(), false)
		if n.Type != nil {
			e.emitExpr(n.Type)
		}
		for _, elt := range n.Elts {
			e.emitExpr(elt)
		}
	case *ast.KeyValueExpr:
		e.add("KV", n.Colon, false)
		e.emitExpr(n.Key)
		e.emitExpr(n.Value)
	case *ast.FuncLit:
		e.add("FUNCLIT", n.Pos(), false)
		e.emitBlock(n.Body)
	case *ast.ArrayType:
		e.add("ARRAY", n.Pos(), false)
		e.emitExpr(n.Elt)
	case *ast.MapType:
		e.add("MAP", n.Pos(), false)
		e.emitExpr(n.Key)
		e.emitExpr(n.Value)
	case *ast.ChanType:
		e.add("CHAN", n.Pos(), false)
		e.emitExpr(n.Value)
	case *ast.StructType:
		e.add("STRUCT", n.Pos(), false)
	case *ast.InterfaceType:
		e.add("IFACE", n.Pos(), false)
	case *ast.Ellipsis:
		e.add("ELLIPSIS", n.Pos(), false)
		if n.Elt != nil {
			e.emitExpr(n.Elt)
		}
	}
}

type windowOcc struct {
	funcIdx int
	tokIdx  int
}

type rawDuplicate struct {
	funcA, funcB int
	tokA, tokB   int
	length       int
}

// maxFullDupBucket is the largest token-window bucket compared pairwise; larger
// buckets only compare their first occurrence against the rest.
const maxFullDupBucket = 16

// detectDuplicates finds statement-aligned normalized AST token blocks shared
// across production functions. It also returns how many buckets were sampled
// because they exceeded maxFullDupBucket occurrences.
func detectDuplicates(streams []funcTokenStream, minTokens, minLines int) ([]DuplicatePair, int) {
	if minTokens < 1 {
		minTokens = 1
	}
	if minLines < 1 {
		minLines = 1
	}

	buckets := make(map[uint64][]windowOcc)
	for fi, s := range streams {
		toks := s.tokens
		if len(toks) < minTokens {
			continue
		}
		for i := 0; i+minTokens <= len(toks); i++ {
			if !toks[i].stmtStart {
				continue
			}
			h := hashTokens(toks[i : i+minTokens])
			buckets[h] = append(buckets[h], windowOcc{funcIdx: fi, tokIdx: i})
		}
	}

	var candidates []rawDuplicate
	seenStarts := make(map[[4]int]struct{})
	sampled := 0

	for _, occs := range buckets {
		if len(occs) < 2 {
			continue
		}
		limitI := len(occs)
		if len(occs) > maxFullDupBucket {
			limitI = 1
			sampled++
		}
		for i := 0; i < limitI; i++ {
			for j := i + 1; j < len(occs); j++ {
				a, b := occs[i], occs[j]
				if a.funcIdx > b.funcIdx || (a.funcIdx == b.funcIdx && a.tokIdx > b.tokIdx) {
					a, b = b, a
				}
				key := [4]int{a.funcIdx, a.tokIdx, b.funcIdx, b.tokIdx}
				if _, dup := seenStarts[key]; dup {
					continue
				}
				seenStarts[key] = struct{}{}

				tA := streams[a.funcIdx].tokens
				tB := streams[b.funcIdx].tokens
				if a.funcIdx == b.funcIdx && a.tokIdx+minTokens > b.tokIdx {
					continue
				}
				if !tokensEqual(tA[a.tokIdx:a.tokIdx+minTokens], tB[b.tokIdx:b.tokIdx+minTokens]) {
					continue
				}
				k := minTokens
				for a.tokIdx+k < len(tA) && b.tokIdx+k < len(tB) {
					if a.funcIdx == b.funcIdx && a.tokIdx+k >= b.tokIdx {
						break
					}
					if tA[a.tokIdx+k].sym != tB[b.tokIdx+k].sym {
						break
					}
					k++
				}
				candidates = append(candidates, rawDuplicate{
					funcA:  a.funcIdx,
					funcB:  b.funcIdx,
					tokA:   a.tokIdx,
					tokB:   b.tokIdx,
					length: k,
				})
			}
		}
	}

	// Keep the longest non-overlapping clone per pair of functions.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].length != candidates[j].length {
			return candidates[i].length > candidates[j].length
		}
		if candidates[i].funcA != candidates[j].funcA {
			return candidates[i].funcA < candidates[j].funcA
		}
		if candidates[i].funcB != candidates[j].funcB {
			return candidates[i].funcB < candidates[j].funcB
		}
		if candidates[i].tokA != candidates[j].tokA {
			return candidates[i].tokA < candidates[j].tokA
		}
		return candidates[i].tokB < candidates[j].tokB
	})

	acceptedByPair := make(map[[2]int][]rawDuplicate)
	var pairs []DuplicatePair

	for _, c := range candidates {
		pk := [2]int{c.funcA, c.funcB}
		overlaps := false
		for _, prev := range acceptedByPair[pk] {
			if rangesOverlap(c.tokA, c.tokA+c.length, prev.tokA, prev.tokA+prev.length) &&
				rangesOverlap(c.tokB, c.tokB+c.length, prev.tokB, prev.tokB+prev.length) {
				overlaps = true
				break
			}
		}
		if overlaps {
			continue
		}

		sA := streams[c.funcA]
		sB := streams[c.funcB]
		startA, endA := tokenLineSpan(sA.tokens[c.tokA : c.tokA+c.length])
		startB, endB := tokenLineSpan(sB.tokens[c.tokB : c.tokB+c.length])
		linesA := endA - startA + 1
		linesB := endB - startB + 1
		if linesA < minLines || linesB < minLines {
			continue
		}

		acceptedByPair[pk] = append(acceptedByPair[pk], c)
		pairs = append(pairs, DuplicatePair{
			FileA:      sA.file,
			FuncA:      sA.name,
			StartLineA: startA,
			EndLineA:   endA,
			FileB:      sB.file,
			FuncB:      sB.name,
			StartLineB: startB,
			EndLineB:   endB,
			Tokens:     c.length,
			LinesA:     linesA,
			LinesB:     linesB,
		})
	}

	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].Tokens != pairs[j].Tokens {
			return pairs[i].Tokens > pairs[j].Tokens
		}
		if pairs[i].FileA != pairs[j].FileA {
			return pairs[i].FileA < pairs[j].FileA
		}
		if pairs[i].StartLineA != pairs[j].StartLineA {
			return pairs[i].StartLineA < pairs[j].StartLineA
		}
		if pairs[i].FileB != pairs[j].FileB {
			return pairs[i].FileB < pairs[j].FileB
		}
		return pairs[i].StartLineB < pairs[j].StartLineB
	})

	return pairs, sampled
}

func hashTokens(toks []normTok) uint64 {
	h := fnv.New64a()
	for _, t := range toks {
		_, _ = h.Write([]byte(t.sym))
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

func tokensEqual(a, b []normTok) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].sym != b[i].sym {
			return false
		}
	}
	return true
}

func rangesOverlap(aStart, aEnd, bStart, bEnd int) bool {
	return aStart < bEnd && bStart < aEnd
}

func tokenLineSpan(toks []normTok) (start, end int) {
	for _, t := range toks {
		if t.line <= 0 {
			continue
		}
		if start == 0 || t.line < start {
			start = t.line
		}
		if t.line > end {
			end = t.line
		}
	}
	return start, end
}
