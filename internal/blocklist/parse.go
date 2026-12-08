// Package blocklist keeps the ad and tracker domain lists the browsers'
// egress forwarders block (PROJ-119): it downloads them into the data dir,
// refreshes them every few days with conditional requests, and compiles
// them into one internal/domainset set, which each browser container gets
// as a file.
//
// Lists come from the internet, so parsing them is bounded: lines over
// maxLine bytes are skipped, a list over maxListBytes isn't read, the
// compiled set holds at most domainset.MaxNames names (and as many
// exceptions), and nothing a list says becomes a pattern: only whole names
// are kept.
package blocklist

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/netip"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/Oni-giri/browser-pier/internal/domainset"
)

const (
	// maxLine is the longest line read; a longer one is skipped and counted.
	maxLine = 1024
	// maxListBytes is the most a list may weigh, downloaded or on disk.
	maxListBytes = 32 << 20
)

// Stats counts what parsing a list kept and skipped.
type Stats struct {
	Lines      int // every line, blank and comment ones included
	Names      int // names kept (before duplicates across lists are removed)
	Exceptions int // names kept from @@||name^ exceptions
	Comments   int // blank lines and comments
	Skipped    int // lines in no known form: element hiding, paths, options, other exceptions, other addresses
	Invalid    int // lines in a known form whose name isn't one we keep (a public suffix, an IP address, a bad name)
	Long       int // lines over maxLine bytes
}

func (s *Stats) add(o Stats) {
	s.Lines += o.Lines
	s.Names += o.Names
	s.Exceptions += o.Exceptions
	s.Comments += o.Comments
	s.Skipped += o.Skipped
	s.Invalid += o.Invalid
	s.Long += o.Long
}

// Parse reads a list and calls block with each name it blocks, and except
// with each name an exception lets through. It knows
//
//   - the hosts format, "0.0.0.0 ads.example.com" (also 127.0.0.1, :: and
//     ::1), with one or more names a line and # comments;
//   - Adblock Plus rules of the exact form "||ads.example.com^", with !
//     comments and a [Adblock Plus …] header;
//   - Adblock Plus exceptions of the exact form "@@||ads.example.com^";
//   - a bare name alone on its line.
//
// Every other line is skipped and counted: an ABP rule or exception with
// options ($third-party), a path or a wildcard can't be applied by name
// alone. Names in Unicode are converted to punycode. Public suffixes (com,
// co.uk, github.io…) are refused, so a list can't block a whole top-level
// domain. Parse never panics and holds at most maxLine bytes of a line.
func Parse(r io.Reader, block, except func(name string)) (Stats, error) {
	var st Stats
	keep := func(raw string) {
		if name, ok := clean(raw); ok {
			st.Names++
			block(name)
		} else {
			st.Invalid++
		}
	}
	// abpName is the name of a rule of the exact form "||name^", or false.
	abpName := func(rule string) (string, bool) {
		rest, ok := strings.CutPrefix(rule, "||")
		if !ok {
			return "", false
		}
		name, ok := strings.CutSuffix(rest, "^")
		if !ok || name == "" || strings.ContainsAny(name, "/*^$|@#:?=&,~") {
			return "", false
		}
		return name, true
	}
	long, err := scanLines(r, maxLine, func(b []byte) {
		st.Lines++
		line := strings.TrimSpace(string(b))
		switch {
		case line == "", line[0] == '#', line[0] == '!', line[0] == '[':
			st.Comments++
		case strings.HasPrefix(line, "||"):
			name, ok := abpName(line)
			if !ok {
				st.Skipped++
				return
			}
			keep(name)
		case strings.HasPrefix(line, "@@"):
			raw, ok := abpName(line[2:])
			if !ok {
				st.Skipped++
				return
			}
			if name, ok := clean(raw); ok {
				st.Exceptions++
				except(name)
			} else {
				st.Invalid++
			}
		default:
			if i := strings.IndexByte(line, '#'); i >= 0 {
				if c := line[i-1]; c != ' ' && c != '\t' {
					// Not a comment: element hiding (example.com##.ad).
					st.Skipped++
					return
				}
				line = line[:i]
			}
			f := strings.Fields(line)
			if len(f) == 1 && !strings.ContainsAny(f[0], "/*^$|@:?=&,~") {
				keep(f[0]) // a bare name
				return
			}
			if len(f) < 2 {
				st.Skipped++
				return
			}
			ip, err := netip.ParseAddr(f[0])
			if err != nil || (!ip.IsUnspecified() && !ip.IsLoopback()) {
				// An address that sends the name somewhere real isn't a block.
				st.Skipped++
				return
			}
			for _, n := range f[1:] {
				keep(n)
			}
		}
	})
	st.Lines += long
	st.Long = long
	return st, err
}

// clean returns raw as a name the set keeps, or false: valid, at least two
// labels, in punycode, not an IP address, not a public suffix.
func clean(raw string) (string, bool) {
	if !utf8.ValidString(raw) {
		return "", false
	}
	if !isASCII(raw) {
		// idna's Lookup profile also maps case and width.
		a, err := idna.Lookup.ToASCII(raw)
		if err != nil {
			return "", false
		}
		raw = a
	}
	name, ok := domainset.Normalize(raw)
	if !ok {
		return "", false
	}
	if suffix, _ := publicsuffix.PublicSuffix(name); suffix == name {
		return "", false
	}
	return name, true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// scanLines calls line with each line of r, without its line ending.
// Lines over maxLen bytes are skipped whole and counted in long; no more
// than maxLen bytes of one are held.
func scanLines(r io.Reader, maxLen int, line func([]byte)) (long int, err error) {
	br := bufio.NewReaderSize(r, maxLen+2) // room for "\r\n"
	for {
		b, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			long++
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			if errors.Is(err, io.EOF) {
				return long, nil
			}
			if err != nil {
				return long, err
			}
			continue
		}
		if len(b) > 0 {
			b = bytes.TrimSuffix(bytes.TrimSuffix(b, []byte("\n")), []byte("\r"))
			if len(b) > maxLen {
				long++
			} else {
				line(b)
			}
		}
		if errors.Is(err, io.EOF) {
			return long, nil
		}
		if err != nil {
			return long, err
		}
	}
}

// compiler gathers names from several lists into one set: the first
// domainset.MaxNames distinct names, in the order the lists give them,
// dropping names covered by domainset.Allowed or by an exception.
//
// An exception from any list, before or after the rule, removes the name
// it gives and every listed subdomain of it: @@||ads.example.com^ drops
// ads.example.com and x.ads.example.com, never notads.example.com or
// example.com. The set is flat (a name blocks its subdomains, and nothing
// says "except"), so an exception can't open a hole under a blocked
// parent: with ||example.com^ listed, @@||good.example.com^ leaves
// good.example.com blocked.
//
// Exceptions apply once every list is read, since a later list's exception
// counts too. A name an exception already seen covers takes no place under
// the cap; one an exception removes later took its place, so when the
// lists hold more than the cap, a late exception leaves room that names
// past the cap don't get back.
type compiler struct {
	seen       map[string]struct{}
	over       int // distinct names past the cap, dropped
	except     map[string]struct{}
	exceptOver int // distinct exceptions past the cap, dropped
}

func newCompiler() *compiler {
	return &compiler{seen: map[string]struct{}{}, except: map[string]struct{}{}}
}

func (c *compiler) add(name string) {
	if domainset.Allowed(name) || c.excepted(name) {
		return
	}
	if _, ok := c.seen[name]; ok {
		return
	}
	if len(c.seen) >= domainset.MaxNames {
		c.over++
		return
	}
	c.seen[name] = struct{}{}
}

// addException records an exception, up to domainset.MaxNames of them, so
// a list of nothing but exceptions can't take more memory than the set.
func (c *compiler) addException(name string) {
	if _, ok := c.except[name]; ok {
		return
	}
	if len(c.except) >= domainset.MaxNames {
		c.exceptOver++
		return
	}
	c.except[name] = struct{}{}
}

// excepted reports whether name or one of its parent domains has an
// exception.
func (c *compiler) excepted(name string) bool {
	if len(c.except) == 0 {
		return false
	}
	for {
		if _, ok := c.except[name]; ok {
			return true
		}
		i := strings.IndexByte(name, '.')
		if i < 0 {
			return false
		}
		name = name[i+1:]
	}
}

func (c *compiler) set() *domainset.Set {
	names := make([]string, 0, len(c.seen))
	for n := range c.seen {
		if !c.excepted(n) {
			names = append(names, n)
		}
	}
	return domainset.Build(names)
}
