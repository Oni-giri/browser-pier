package docs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	inlineCodeRE = regexp.MustCompile("`[^`]+`")
	headingRE    = regexp.MustCompile(`^(#{1,6})\s+(.+)$`)
	fenceRE      = regexp.MustCompile("^(`{3,}|~{3,})(.*)$")
	badLinkRE    = regexp.MustCompile(`(?i)\[(?:this link|click here)\]`)
	bannedProse  = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bsimply\b`),
		regexp.MustCompile(`(?i)\bjust\b`),
		regexp.MustCompile(`(?i)\beasily\b`),
		regexp.MustCompile(`(?i)\bstraightforward\b`),
		regexp.MustCompile(`(?i)\bseamless\b`),
		regexp.MustCompile(`(?i)\bpowerful\b`),
		regexp.MustCompile(`(?i)\brobust\b`),
		regexp.MustCompile(`(?i)\bcomprehensive\b`),
		regexp.MustCompile(`(?i)\bcutting-edge\b`),
		regexp.MustCompile(`(?i)\bleverage\b`),
		regexp.MustCompile(`(?i)\butilize\b`),
		regexp.MustCompile(`(?i)\bfacilitate\b`),
		regexp.MustCompile(`(?i)\bit's important to note that\b`),
		regexp.MustCompile(`(?i)\bnote that\b`),
		regexp.MustCompile(`(?i)\bin order to\b`),
		regexp.MustCompile(`(?i)\bplease\b`),
		regexp.MustCompile(`(?i)\be\.g\.`),
		regexp.MustCompile(`(?i)\bi\.e\.`),
		regexp.MustCompile(`(?i)\bclick here\b`),
		regexp.MustCompile(`(?i)\bthe user\b`),
		// "API key" and "master password" are valid for Bitwarden/Vaultwarden vault docs.
		regexp.MustCompile(`(?i)\bmagic link\b`),
		regexp.MustCompile(`(?i)\bVNC\b`),
		regexp.MustCompile(`(?i)\bremote desktop\b`),
		regexp.MustCompile(`(?i)\bpasscode\b`),
		regexp.MustCompile(`(?i)\bCDP mode\b`),
		regexp.MustCompile(`(?i)\bhuman mode\b`),
		regexp.MustCompile(`(?i)\bhuman-in-the-loop\b`),
	}
)

// TestDocsSiteStyle enforces the mechanically checkable rules of site/STYLE.md
// across every page in site/src/content/docs.
func TestDocsSiteStyle(t *testing.T) {
	root := filepath.Join("..", "..", "site", "src", "content", "docs")
	var checked int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := filepath.Ext(path)
		if ext == ".mdx" {
			t.Errorf("%s: docs pages must be plain .md, not .mdx", path)
			return nil
		}
		if ext != ".md" {
			return nil
		}
		checked++
		raw, err := os.ReadFile(path) //nolint:gosec // fixed repo docs path
		if err != nil {
			t.Fatal(err)
		}
		checkDocPage(t, path, string(raw))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no markdown docs under site/src/content/docs")
	}
}

func nonEmptyYAMLValue(raw string) bool {
	v := strings.TrimSpace(raw)
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		v = strings.TrimSpace(v[1 : len(v)-1])
	}
	return v != ""
}

func checkDocPage(t *testing.T, path, content string) {
	t.Helper()
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		t.Errorf("%s: missing YAML front matter", path)
		return
	}
	fmEnd := -1
	var hasTitle, hasDesc bool
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			fmEnd = i
			break
		}
		// Match top-level keys only (no leading indentation).
		if v, ok := strings.CutPrefix(lines[i], "title:"); ok && nonEmptyYAMLValue(v) {
			hasTitle = true
		}
		if v, ok := strings.CutPrefix(lines[i], "description:"); ok && nonEmptyYAMLValue(v) {
			hasDesc = true
		}
	}
	if fmEnd < 0 {
		t.Errorf("%s: unterminated YAML front matter", path)
		return
	}
	if !hasTitle || !hasDesc {
		t.Errorf("%s: front matter must set non-empty title and description", path)
	}

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	fenceStartLine := 0
	prevHeading := 1
	for i := fmEnd + 1; i < len(lines); i++ {
		lineNo := i + 1
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if m := fenceRE.FindStringSubmatch(trimmed); m != nil {
			marker, rest := m[1], strings.TrimSpace(m[2])
			if !inFence {
				inFence = true
				fenceChar = marker[0]
				fenceLen = len(marker)
				fenceStartLine = lineNo
				if rest == "" {
					t.Errorf("%s:%d: fenced code block must declare a language", path, lineNo)
				}
			} else if marker[0] == fenceChar && len(marker) >= fenceLen && rest == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if inFence {
			continue
		}
		if m := headingRE.FindStringSubmatch(line); m != nil {
			lvl := len(m[1])
			if lvl == 1 {
				t.Errorf("%s:%d: body must not contain H1 (# ); front matter title is the H1", path, lineNo)
			} else if lvl > prevHeading+1 {
				t.Errorf("%s:%d: skipped heading level (%d -> %d)", path, lineNo, prevHeading, lvl)
			}
			prevHeading = lvl
		}
		prose := inlineCodeRE.ReplaceAllString(line, "")
		if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
			noEscaped := strings.ReplaceAll(strings.TrimSpace(prose), `\|`, "")
			cols := strings.Count(noEscaped, "|") - 1
			if cols > 4 {
				t.Errorf("%s:%d: table has %d columns, max is 4", path, lineNo, cols)
			}
		}
		if badLinkRE.MatchString(prose) {
			t.Errorf("%s:%d: link text must name the destination, not 'this link' or 'click here'", path, lineNo)
		}
		for _, re := range bannedProse {
			if re.MatchString(prose) {
				t.Errorf("%s:%d: forbidden term/word matching %s", path, lineNo, re.String())
			}
		}
	}
	if inFence {
		t.Errorf("%s:%d: unclosed fenced code block", path, fenceStartLine)
	}
}
