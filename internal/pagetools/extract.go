package pagetools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// extract reads named values off the active tab by CSS selector, for an
// agent that knows a page's markup and wants its data as JSON (a list of
// results, a price) rather than an outline to read. The schema is checked
// here, before anything connects; the page function gets it as an
// argument, never as source, runs in the isolated world, writes nothing,
// and reads only rendered elements' text and a few attributes. What it
// returns is checked again here, capped, scrubbed of filled secrets and
// fenced.

const (
	// maxSchema caps the schema's JSON; maxSchemaNodes its fields and
	// lists together, maxListDepth how deep lists nest.
	maxSchema      = 8 << 10
	maxSchemaNodes = 50
	maxListDepth   = 3
	maxSelector    = 512
	maxFieldName   = 64
	// maxExtractItems caps the list items read, all lists together;
	// maxExtractValue one value, in characters; maxExtractTotal the
	// answer's values together, in bytes; maxExtractURL an address.
	maxExtractItems = 500
	maxExtractValue = 1000
	maxExtractTotal = 100 << 10
	maxExtractURL   = 512
)

// extractAttrs are the only attributes extract reads: ones a person sees
// or follows. Values, handlers, data-* and the like stay in the page.
var extractAttrs = map[string]bool{"href": true, "src": true, "alt": true, "title": true, "datetime": true}

// ExtractIn is extract's input.
type ExtractIn struct {
	// Schema maps names to what to read, as SPEC §8 says:
	// {"items": ["li.result", {"title": "h3", "url": "a@href"}]}.
	Schema json.RawMessage `json:"schema"`
}

// xnode is one node of a checked schema. Its JSON is what the page
// function gets: k is "v" (one value: the first match's text, or its
// attribute a), "o" (an object: f's fields, in order, read from the same
// element) or "l" (a list: each rendered match, read as i).
type xnode struct {
	K    string   `json:"k"`
	Sel  string   `json:"sel,omitempty"`
	Attr string   `json:"attr,omitempty"`
	F    []xfield `json:"f,omitempty"`
	I    *xnode   `json:"i,omitempty"`
}

// xfield is one named field of an object. Names stay here: the page
// function answers an object as its values in order.
type xfield struct {
	name string
	node *xnode
}

func (f xfield) MarshalJSON() ([]byte, error) { return json.Marshal(f.node) }

var fieldName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// bareAttr is what follows a selector's last "@" when it names an
// attribute; anything else there ("x@y\"]") is part of the selector.
var bareAttr = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

func schemaError(format string, a ...any) *Error {
	return &Error{Status: 400, Msg: "schema: " + fmt.Sprintf(format, a...)}
}

// parseSchema checks a schema and turns it into the tree the page
// function reads. The top is an object of fields; a field is a selector
// ("h3", "a@href", ":scope" for the element itself), or a list:
// [selector] (each match's text, or its attribute: ["a@href"]),
// [selector, "sub@attr"] or [selector, {fields}].
func parseSchema(raw json.RawMessage) (*xnode, error) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0 || string(raw) == "null":
		return nil, schemaError(`say what to read, like {"items": ["li.result", {"title": "h3", "url": "a@href"}]}`)
	case len(raw) > maxSchema:
		return nil, schemaError("at most %d bytes", maxSchema)
	case !json.Valid(raw):
		return nil, schemaError("not valid JSON")
	}
	var p schemaParser
	return p.object(raw, 0)
}

// schemaParser counts a schema's fields and lists as it reads them.
type schemaParser struct{ nodes int }

const listForm = `a list is [selector], [selector, "sub@attr"] or [selector, {fields}]`

// object reads an object of fields, in their order.
func (p *schemaParser) object(raw json.RawMessage, depth int) (*xnode, error) {
	if raw[0] != '{' {
		return nil, schemaError(`want an object of fields, like {"title": "h3"}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	_, _ = dec.Token() // "{"
	n := &xnode{K: "o"}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, schemaError("not valid JSON")
		}
		name, _ := t.(string)
		switch {
		case len(name) > maxFieldName || !fieldName.MatchString(name):
			return nil, schemaError("field names are 1 to %d letters, digits, _ or -, starting with a letter or _", maxFieldName)
		case seen[name]:
			return nil, schemaError("field %q is there twice", name)
		}
		seen[name] = true
		if p.nodes++; p.nodes > maxSchemaNodes {
			return nil, schemaError("at most %d fields and lists", maxSchemaNodes)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, schemaError("not valid JSON")
		}
		node, err := p.value(v, depth)
		if err != nil {
			return nil, err
		}
		n.F = append(n.F, xfield{name: name, node: node})
	}
	if len(n.F) == 0 {
		return nil, schemaError("an object needs at least one field")
	}
	return n, nil
}

// value reads a field's value: a selector or a list.
func (p *schemaParser) value(raw json.RawMessage, depth int) (*xnode, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return leaf(s)
	}
	var list []json.RawMessage
	if raw[0] != '[' || json.Unmarshal(raw, &list) != nil {
		return nil, schemaError(`a field is a selector like "h3" or "a@href", or a list like ["li", {"name": "h3"}]`)
	}
	if depth >= maxListDepth {
		return nil, schemaError("lists nest at most %d deep", maxListDepth)
	}
	if len(list) < 1 || len(list) > 2 || json.Unmarshal(list[0], &s) != nil {
		return nil, schemaError(listForm)
	}
	if len(list) == 1 {
		// Each match's text, or ["a@href"] its attribute.
		of, err := leaf(s)
		if err != nil {
			return nil, err
		}
		return &xnode{K: "l", Sel: of.Sel, I: &xnode{K: "v", Sel: ":scope", Attr: of.Attr}}, nil
	}
	sel, err := selector(s)
	if err != nil {
		return nil, err
	}
	var item *xnode
	if list[1][0] == '{' {
		item, err = p.object(list[1], depth+1)
	} else if json.Unmarshal(list[1], &s) == nil {
		item, err = leaf(s)
	} else {
		err = schemaError(listForm)
	}
	if err != nil {
		return nil, err
	}
	return &xnode{K: "l", Sel: sel, I: item}, nil
}

// leaf reads "selector" or "selector@attr".
func leaf(s string) (*xnode, error) {
	n := &xnode{K: "v"}
	if at := strings.LastIndexByte(s, '@'); at >= 0 && bareAttr.MatchString(s[at+1:]) {
		attr := strings.ToLower(s[at+1:])
		if !extractAttrs[attr] {
			return nil, schemaError("attribute %q: only href, src, alt, title and datetime are read", capText(s[at+1:], 40))
		}
		n.Attr, s = attr, s[:at]
		if strings.TrimSpace(s) == "" {
			return nil, schemaError(`"@%s" needs a selector; ":scope@%s" is the element itself`, attr, attr)
		}
	}
	sel, err := selector(s)
	if err != nil {
		return nil, err
	}
	n.Sel = sel
	return n, nil
}

// selector checks a CSS selector as far as it can be checked here; the
// page refuses what isn't valid CSS. XPath isn't taken.
func selector(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", schemaError("an empty selector")
	case len(s) > maxSelector:
		return "", schemaError("a selector is at most %d bytes", maxSelector)
	case !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl):
		return "", schemaError("a selector with control characters")
	case strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "(") || strings.HasPrefix(strings.ToLower(s), "xpath"):
		return "", schemaError("%s is XPath; extract takes CSS selectors", quote(capText(s, 60)))
	case strings.ContainsAny(s, "{};"):
		return "", schemaError("%s isn't a CSS selector", quote(capText(s, 60)))
	}
	return s, nil
}

// jsExtract reads a checked schema off the page, in the isolated world,
// called on its globalThis with the schema and caps as arguments. It
// writes nothing. A value is null unless its element is rendered (not
// display:none, visibility:hidden or under them), and never comes from a
// form field (an input, a textarea, a select), a script, a style or a
// template; a hidden or password input gives nothing at all. href and src
// are absolute http(s) addresses (href also mailto) without a user name,
// of at most caps.url characters. It stops reading items at caps.items and
// values once caps.total is spent, before it keeps more. Shadow roots and
// iframes aren't entered: querySelectorAll doesn't.
const jsExtract = `/*bp:extract*/ function(tree, caps) {
  'use strict';
  const ATTRS = ['href', 'src', 'alt', 'title', 'datetime'];
  const NOTEXT = ['SCRIPT', 'STYLE', 'TEMPLATE', 'NOSCRIPT', 'INPUT', 'TEXTAREA', 'SELECT', 'OPTION'];
  let left = caps.total, kept = 0, dropped = 0, cut = false, full = false;
  const keep = s => {
    if (s.length > caps.value) { s = s.slice(0, caps.value); cut = true; }
    if (s.length + 8 > left) { full = true; return null; }
    left -= s.length + 8;
    return s;
  };
  const rendered = el => el.isConnected && (!el.checkVisibility || el.checkVisibility({checkVisibilityCSS: true, visibilityProperty: true}));
  const value = (el, attr) => {
    if (!el || full || !rendered(el)) return null;
    if (el.tagName === 'INPUT' && /^(hidden|password)$/i.test(el.type)) return null;
    if (!attr) {
      if (NOTEXT.includes(el.tagName)) return null;
      const t = el.innerText;
      if (typeof t !== 'string') return null;
      return keep(t.slice(0, caps.value * 4).replace(/\s+/g, ' ').trim());
    }
    if (!ATTRS.includes(attr)) return null;
    const raw = el.getAttribute(attr);
    if (raw === null) return null;
    if (attr === 'href' || attr === 'src') {
      let u;
      try { u = new URL(raw.slice(0, caps.url * 4).trim(), el.baseURI); } catch (e) { return null; }
      const ok = u.protocol === 'http:' || u.protocol === 'https:' || (attr === 'href' && u.protocol === 'mailto:');
      if (!ok || u.username || u.password || u.href.length > caps.url) return null;
      return keep(u.href);
    }
    return keep(raw.slice(0, caps.value * 4).replace(/\s+/g, ' ').trim());
  };
  const one = (scope, sel) => sel === ':scope' ? (scope.nodeType === 9 ? scope.documentElement : scope) : scope.querySelector(sel);
  const read = (n, scope) => {
    if (n.k === 'v') return value(one(scope, n.sel), n.attr);
    if (n.k === 'o') return n.f.map(f => read(f, scope));
    const all = scope.querySelectorAll(n.sel), out = [];
    for (let i = 0; i < all.length; i++) {
      if (kept >= caps.items || full) { dropped += all.length - i; break; }
      if (!rendered(all[i])) continue;
      kept++;
      out.push(read(n.i, all[i]));
    }
    return out;
  };
  const sels = [];
  const walk = n => { if (n.sel && n.sel !== ':scope') sels.push(n.sel); (n.f || []).forEach(walk); if (n.i) walk(n.i); };
  walk(tree);
  const probe = document.createDocumentFragment();
  for (const s of sels) {
    try { probe.querySelector(s); } catch (e) { return {bad: s}; }
  }
  return {url: location.href, title: document.title, data: read(tree, document), kept, dropped, cut, full};
}`

// extractResult is what jsExtract answers.
type extractResult struct {
	Bad     string          `json:"bad"`
	URL     string          `json:"url"`
	Title   string          `json:"title"`
	Data    json.RawMessage `json:"data"`
	Kept    int             `json:"kept"`
	Dropped int             `json:"dropped"`
	Cut     bool            `json:"cut"`
	Full    bool            `json:"full"`
}

// Extract reads the active tab's values by the schema and answers them
// as JSON in the page envelope, with what was left out said after it.
func (t *Tools) Extract(ctx context.Context, s sessions.Session, who Caller, in ExtractIn) (string, error) {
	tree, err := parseSchema(in.Schema)
	if err != nil {
		return "", err
	}
	return t.run(ctx, s, who, func(c *call) (string, error) {
		ctx := c.lease.Ctx
		// The answer and what makes it are held in memory: a read slot.
		release, err := c.readSlot(ctx)
		if err != nil {
			return "", err
		}
		defer release()
		var r extractResult
		if err := c.callGlobal(ctx, jsExtract, []any{tree, map[string]int{"items": maxExtractItems, "value": maxExtractValue, "total": maxExtractTotal, "url": maxExtractURL}}, &r); err != nil {
			return "", err
		}
		if r.Bad != "" {
			return "", schemaError("%s isn't a valid CSS selector", quote(capText(r.Bad, 60)))
		}
		w := extractWriter{scrub: c.scrubAll()}
		w.node(tree, r.Data)
		c.noteTitle(r.Title)
		c.note("Extracted " + plural(w.count(tree), "item"))
		var notes []string
		if dropped := r.Dropped + w.dropped; dropped > 0 || r.Kept > maxExtractItems {
			notes = append(notes, fmt.Sprintf("Lists stop at %d items in all: %s more matches weren't read.", maxExtractItems, thousands(dropped)))
		}
		if r.Cut || w.cut {
			notes = append(notes, fmt.Sprintf("Values longer than %s characters were cut.", thousands(maxExtractValue)))
		}
		if r.Full || w.full {
			notes = append(notes, fmt.Sprintf("The values reached %d kB: the rest are null.", maxExtractTotal>>10))
		}
		return c.pageResult("extracted data", r.URL, r.Title, "json", w.b.String(), strings.Join(notes, " "), true), nil
	})
}

// callGlobal calls fn on the isolated world's globalThis with args, which
// go as arguments, never into the source. The world dies with its
// document, so after a navigation it is made again.
func (c *call) callGlobal(ctx context.Context, fn string, args []any, out any) error {
	as := make([]map[string]any, len(args))
	for i, a := range args {
		as[i] = map[string]any{"value": a}
	}
	for try := 0; ; try++ {
		if err := c.refresh(ctx); err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, c.t.quick)
		g, err := c.tgt.EvalObject(cctx, c.world, "globalThis")
		cancel()
		if err == nil {
			var r struct {
				Result           cdp.RemoteObject      `json:"result"`
				ExceptionDetails *cdp.ExceptionDetails `json:"exceptionDetails"`
			}
			err = cdp.WorldGone(c.renderer(ctx, c.t.slow, "Runtime.callFunctionOn", map[string]any{"objectId": g.ObjectID, "functionDeclaration": fn,
				"arguments": as, "returnByValue": true, "silent": true}, &r))
			_ = c.renderer(ctx, c.t.quick, "Runtime.releaseObject", map[string]any{"objectId": g.ObjectID}, nil)
			switch {
			case err == nil && r.ExceptionDetails != nil:
				return fmt.Errorf("script error: %s", r.ExceptionDetails.Text)
			case err == nil:
				return json.Unmarshal(r.Result.Value, out)
			}
		}
		if errors.Is(err, cdp.ErrWorldGone) && try < worldTries {
			c.world = 0 // the document changed under us
			continue
		}
		return c.timedOut(ctx, err)
	}
}

// scrubAll hides what BrowserPier filled into any live session's fields.
// The API scrubs every answer too; scrubbing each value before it is
// JSON-encoded also catches a secret whose characters the encoding
// escapes.
func (c *call) scrubAll() func(string) string {
	if c.t.m == nil {
		return func(s string) string { return s }
	}
	return c.t.m.Scrubber(func(string) bool { return true }).String
}

// extractWriter writes the page function's answer as JSON, by the
// schema, checking it again: a value is a string or null, an object has
// the schema's fields, a list at most maxExtractItems items in all, every
// value at most maxExtractValue characters and all of them maxExtractTotal
// bytes. Anything else is null. Strings lose invisible characters, are
// scrubbed, and are written with "<", ">" and "&" escaped, so no page
// string can make a tag.
type extractWriter struct {
	b     strings.Builder
	scrub func(string) string
	left  int
	// items counts the list items written and values the values (not
	// null); dropped the list items past the cap here.
	items, values, dropped int
	cut, full              bool
	started                bool
}

// count is how many items the activity log says were extracted: the
// list items, or with no list the values found.
func (w *extractWriter) count(tree *xnode) int {
	if hasList(tree) {
		return w.items
	}
	return w.values
}

func hasList(n *xnode) bool {
	if n.K == "l" {
		return true
	}
	for _, f := range n.F {
		if hasList(f.node) {
			return true
		}
	}
	return false
}

func (w *extractWriter) node(n *xnode, raw json.RawMessage) {
	if !w.started {
		w.started, w.left = true, maxExtractTotal
	}
	switch n.K {
	case "o":
		var vals []json.RawMessage
		_ = json.Unmarshal(raw, &vals)
		w.b.WriteByte('{')
		for i, f := range n.F {
			if i > 0 {
				w.b.WriteByte(',')
			}
			name, _ := json.Marshal(f.name)
			w.b.Write(name)
			w.b.WriteByte(':')
			var v json.RawMessage
			if i < len(vals) {
				v = vals[i]
			}
			w.node(f.node, v)
		}
		w.b.WriteByte('}')
	case "l":
		var vals []json.RawMessage
		_ = json.Unmarshal(raw, &vals)
		w.b.WriteByte('[')
		for i, v := range vals {
			if w.items >= maxExtractItems {
				w.dropped += len(vals) - i
				break
			}
			if i > 0 {
				w.b.WriteByte(',')
			}
			w.items++
			w.node(n.I, v)
		}
		w.b.WriteByte(']')
	default:
		w.value(n, raw)
	}
}

func (w *extractWriter) value(n *xnode, raw json.RawMessage) {
	var s *string
	if json.Unmarshal(raw, &s) != nil || s == nil {
		w.b.WriteString("null")
		return
	}
	v := fence.StripInvisible(strings.Join(strings.Fields(*s), " "))
	if n.Attr == "href" || n.Attr == "src" {
		if v = safeAddress(v, n.Attr == "href"); v == "" {
			w.b.WriteString("null")
			return
		}
	} else if c := capText(v, maxExtractValue); c != v {
		v, w.cut = c, true
	}
	out, _ := json.Marshal(w.scrub(v))
	if len(out) > w.left {
		w.full = true
		w.b.WriteString("null")
		return
	}
	w.left -= len(out)
	w.values++
	w.b.Write(out)
}

// safeAddress is u if it is an absolute http or https address (mailto
// too, for a link) without a user name or password, of at most
// maxExtractURL characters; "" otherwise.
func safeAddress(u string, link bool) string {
	if utf8.RuneCountInString(u) > maxExtractURL {
		return ""
	}
	p, err := url.Parse(u)
	if err != nil || p.User != nil {
		return ""
	}
	switch strings.ToLower(p.Scheme) {
	case "http", "https":
		if p.Host == "" {
			return ""
		}
	case "mailto":
		if !link {
			return ""
		}
	default:
		return ""
	}
	return u
}
