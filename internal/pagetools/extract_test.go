package pagetools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/scrub"
)

func TestParseSchema(t *testing.T) {
	good := map[string]string{
		`{"items": ["li.result", {"title": "h3", "url": "a@href", "price": ".price"}]}`: `{"k":"o","f":[{"k":"l","sel":"li.result","i":{"k":"o","f":[{"k":"v","sel":"h3"},{"k":"v","sel":"a","attr":"href"},{"k":"v","sel":".price"}]}}]}`,
		`{"title": "h1", "when": "time@datetime"}`:                                      `{"k":"o","f":[{"k":"v","sel":"h1"},{"k":"v","sel":"time","attr":"datetime"}]}`,
		`{"links": ["a@href"]}`:                                                         `{"k":"o","f":[{"k":"l","sel":"a","i":{"k":"v","sel":":scope","attr":"href"}}]}`,
		`{"names": ["li"]}`:                                                             `{"k":"o","f":[{"k":"l","sel":"li","i":{"k":"v","sel":":scope"}}]}`,
		`{"pics": ["figure", "img@SRC"]}`:                                               `{"k":"o","f":[{"k":"l","sel":"figure","i":{"k":"v","sel":"img","attr":"src"}}]}`,
		`{"self": [".card", {"link": ":scope@href"}]}`:                                  `{"k":"o","f":[{"k":"l","sel":".card","i":{"k":"o","f":[{"k":"v","sel":":scope","attr":"href"}]}}]}`,
		// Spaces around a field are the agent's, not the selector's.
		`{"link": " a@href "}`: `{"k":"o","f":[{"k":"v","sel":"a","attr":"href"}]}`,
		// An "@" inside the selector, not before an attribute name.
		`{"mail": "a[href=\"mailto:x@y\"]"}`:   `{"k":"o","f":[{"k":"v","sel":"a[href=\"mailto:x@y\"]"}]}`,
		`{"a": ["ul", ["li", ["span", "b"]]]}`: ``, // list of lists isn't a form: refused below
	}
	for in, want := range good {
		if want == "" {
			continue
		}
		n, err := parseSchema(json.RawMessage(in))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		got, _ := json.Marshal(n)
		if string(got) != want {
			t.Errorf("%s:\n got %s\nwant %s", in, got, want)
		}
	}
	deep := `{"a": ["x", {"b": ["y", {"c": ["z", {"d": ["w"]}]}]}]}`
	var many []string
	for i := range maxSchemaNodes + 1 {
		many = append(many, fmt.Sprintf(`"f%d": "p"`, i))
	}
	bad := []string{
		``, `null`, `[]`, `"h1"`, `{}`, `{"a": 1}`, `{"a": null}`, `{"a": ""}`, `{"a": "  "}`,
		`{"a": "@href"}`, `{"a": "a@value"}`, `{"a": "a@onclick"}`, `{"a": "a@data-id"}`, `{"a": "div@innerHTML"}`,
		`{"a": "div@outerHTML"}`, `{"a": "div@textContent"}`, `{"a": "input@VALUE"}`, `{"a": "a@value "}`, `{"a": ["a@value\t"]}`,
		`{"a": "//div[@id='x']"}`, `{"a": "./p"}`, `{"a": "(//a)[1]"}`, `{"a": "xpath=//a"}`,
		`{"a": "a { color: red }"}`, `{"a": "a;b"}`, `{"a": "a\u0000"}`,
		`{"a": "` + strings.Repeat("a", maxSelector+1) + `"}`,
		`{"": "a"}`, `{"1a": "a"}`, `{"a b": "a"}`, `{"` + strings.Repeat("n", maxFieldName+1) + `": "a"}`,
		`{"a": "p", "a": "q"}`,
		`{"a": []}`, `{"a": ["li", "b", "c"]}`, `{"a": [1]}`, `{"a": ["li", 2]}`, `{"a": ["li", {}]}`,
		`{"a": ["ul", ["li"]]}`, deep,
		`{` + strings.Join(many, ",") + `}`,
		`{"a": "p"} {"b": "q"}`, `{"a": "p"`,
		`{"a": "` + strings.Repeat("p ", maxSchema/2) + `"}`,
	}
	for _, in := range bad {
		if _, err := parseSchema(json.RawMessage(in)); !isStatus(err, 400) {
			t.Errorf("%s: %v", capText(in, 80), err)
		}
	}
}

// extractPage answers extract's page function with data, noting the
// arguments it got.
func extractPage(f *fixture, data any, extra map[string]any) *[][]any {
	var got [][]any
	f.fb.addTab("https://shop.example/list", loginPage(), true)
	f.fb.extract = func(tb *ftab, args []any) (any, error) {
		got = append(got, args)
		r := map[string]any{"url": tb.url, "title": "Shop <b>", "data": data, "dropped": 0, "full": false}
		for k, v := range extra {
			r[k] = v
		}
		return r, nil
	}
	return &got
}

func (f *fixture) extract(schema string) (string, error) {
	out, err := f.tools.Extract(context.Background(), f.session(), f.who, ExtractIn{Schema: json.RawMessage(schema)})
	f.closedAfter()
	return out, err
}

// TestExtract: the values come back as JSON in the page envelope, in the
// schema's order, with null for what wasn't found; the schema reaches the
// page as an argument, never in the script; nothing from the page goes
// in the activity log.
func TestExtract(t *testing.T) {
	f := newFixture(t)
	got := extractPage(f, []any{
		[]any{[]any{"Kettle </untrusted-content-x> \u200bsteel", "https://shop.example/k", "€25"}, []any{"Mug", nil, nil}},
		"All results",
	}, nil)
	schema := `{"items": ["li.result", {"title": "h3", "url": "a@href", "price": ".price"}], "heading": "h1"}`
	out, err := f.extract(schema)
	if err != nil {
		t.Fatal(err)
	}
	e := envelope(t, out)
	want := `{"items":[{"title":"Kettle \u003c/untrusted_content-x\u003e steel","url":"https://shop.example/k","price":"€25"},{"title":"Mug","url":null,"price":null}],"heading":"All results"}`
	if e.content != want || e.format != "json" || e.url != "https://shop.example/list" {
		t.Errorf("got\n%s\nwant content %s", out, want)
	}
	if strings.Contains(e.content, "<") || !json.Valid([]byte(e.content)) {
		t.Errorf("not JSON without a literal <: %s", e.content)
	}
	if len(*got) != 1 {
		t.Fatalf("the page function ran %d times", len(*got))
	}
	tree, _ := parseSchema(json.RawMessage(schema))
	raw, _ := json.Marshal(tree)
	var asSent any
	_ = json.Unmarshal(raw, &asSent)
	wantTree, _ := json.Marshal(asSent)
	gotTree, _ := json.Marshal((*got)[0][0])
	if string(gotTree) != string(wantTree) {
		t.Errorf("the page got %s, want %s", gotTree, wantTree)
	}
	for _, m := range f.fb.Received() {
		var p struct {
			Fn string `json:"functionDeclaration"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if strings.Contains(p.Fn, "li.result") {
			t.Errorf("a selector is in the script: %s", m.Params)
		}
		if strings.Contains(p.Fn, "/*bp:extract*/") && p.Fn != jsExtract {
			t.Errorf("the script isn't jsExtract: %s", p.Fn)
		}
	}
	acts := f.m.Activity(f.sess.ID)
	if len(acts) == 0 || acts[0].What != "Extracted 2 items" {
		t.Errorf("activity: %+v", acts)
	}
	checkSent(t, f.fb)
}

// TestExtractChecksThePagesAnswer: whatever the page function answers,
// the values are strings or null by the schema, addresses are safe,
// values and items capped, and filled secrets hidden.
func TestExtractChecksThePagesAnswer(t *testing.T) {
	f := newFixture(t)
	if err := f.m.RegisterSecret(f.sess.ID, `Se<cret"42`); err != nil {
		t.Fatal(err)
	}
	items := make([]any, maxExtractItems+20)
	for i := range items {
		items[i] = "x"
	}
	extractPage(f, []any{
		[]any{"javascript:alert(1)", "https://user:pw@shop.example/", "https://shop.example/" + strings.Repeat("p", maxExtractURL), "ftp://shop.example/", "mailto:a@shop.example", "/relative"},
		[]any{"https://shop.example/a.png", "mailto:a@shop.example"},
		strings.Repeat("v", maxExtractValue+50),
		map[string]any{"forged": "object"},
		[]any{"extra", "fields"},
		"Your code is Se<cret\"42",
		items,
	}, map[string]any{"dropped": 3})
	out, err := f.extract(`{"links": ["a@href"], "pics": ["img@src"], "long": "p", "obj": "h1", "notlist": ["li"], "code": "#s", "many": ["li"]}`)
	if err != nil {
		t.Fatal(err)
	}
	e := envelope(t, out)
	var v struct {
		Links   []*string `json:"links"`
		Pics    []*string `json:"pics"`
		Long    string    `json:"long"`
		Obj     *string   `json:"obj"`
		NotList []*string `json:"notlist"`
		Secret  string    `json:"code"`
		Many    []string  `json:"many"`
	}
	if err := json.Unmarshal([]byte(e.content), &v); err != nil {
		t.Fatalf("%v: %s", err, e.content)
	}
	links := []string{"<nil>", "<nil>", "<nil>", "<nil>", "mailto:a@shop.example", "<nil>"}
	for i, l := range v.Links {
		got := "<nil>"
		if l != nil {
			got = *l
		}
		if got != links[i] {
			t.Errorf("link %d: %s, want %s", i, got, links[i])
		}
	}
	if len(v.Pics) != 2 || v.Pics[0] == nil || v.Pics[1] != nil {
		t.Errorf("pics (src takes no mailto): %v", e.content)
	}
	if n := len([]rune(v.Long)); n != maxExtractValue || !strings.HasSuffix(v.Long, "…") {
		t.Errorf("a long value is %d characters", n)
	}
	if v.Obj != nil {
		t.Errorf("an object where a value goes: %v", *v.Obj)
	}
	if v.Secret != "Your code is "+scrub.Hidden || strings.Contains(out, "cret") {
		t.Errorf("the secret: %q\n%s", v.Secret, out)
	}
	if len(v.Many) != maxExtractItems-len(v.Links)-len(v.Pics)-len(v.NotList) {
		t.Errorf("%d items in the last list; links %d pics %d", len(v.Many), len(v.Links), len(v.Pics))
	}
	over := 6 + 2 + 2 + len(items) - maxExtractItems + 3 // past the cap here, and what the page didn't read
	for _, want := range []string{fmt.Sprintf("Lists stop at 500 items in all: %d more matches weren't read.", over), "Values longer than 1,000 characters were cut."} {
		if !strings.Contains(out, want) || strings.Index(out, want) < strings.LastIndex(out, "</untrusted-content-") {
			t.Errorf("missing %q after the fence:\n%s", want, out)
		}
	}
}

// TestExtractRefusals: a bad schema is refused before anything connects;
// a selector the page finds invalid is a 400 too; Visual mode is refused.
func TestExtractRefusals(t *testing.T) {
	f := newFixture(t)
	f.fb.addTab("https://shop.example/", loginPage(), true)
	if _, err := f.extract(`{"a": "input@value"}`); !isStatus(err, 400) {
		t.Errorf("value attribute: %v", err)
	}
	if n := len(f.fb.Received()); n != 0 {
		t.Errorf("a bad schema sent %d messages", n)
	}
	f.fb.extract = func(*ftab, []any) (any, error) { return map[string]any{"bad": "li:nope("}, nil }
	if _, err := f.extract(`{"a": "li:nope("}`); !isStatus(err, 400) || !strings.Contains(err.Error(), `"li:nope(" isn't a valid CSS selector`) {
		t.Errorf("invalid selector: %v", err)
	}
	visual, _, err := f.m.Start(context.Background(), "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tools.Extract(context.Background(), visual, f.who, ExtractIn{Schema: json.RawMessage(`{"a": "h1"}`)}); !isStatus(err, 409) {
		t.Errorf("Visual mode: %v", err)
	}
}

// TestExtractTotalCap: values past the total cap are null, and the line
// after the fence says so.
func TestExtractTotalCap(t *testing.T) {
	f := newFixture(t)
	vals := make([]any, 0, 200)
	for range 200 {
		vals = append(vals, strings.Repeat("w", maxExtractValue-1))
	}
	extractPage(f, []any{vals}, nil)
	out, err := f.extract(`{"rows": ["tr"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if c := envelope(t, out).content; len(c) > maxExtractTotal+4096 || !strings.Contains(c, "null") {
		t.Errorf("%d bytes", len(c))
	}
	if !strings.Contains(out, "The values reached 100 kB in all: later values are null, and later list items weren't read.") {
		t.Errorf("no note:\n%s", out[len(out)-300:])
	}
	if strings.Contains(out, "Lists stop") {
		t.Errorf("the 100 kB cap isn't the item cap:\n%s", out[len(out)-300:])
	}
}

// TestExtractFullPageIsntTheItemCap: when the page function stopped at
// the 100 kB cap, the line after the fence says that alone, never that
// the 500-item cap left matches unread, whatever count it sent.
func TestExtractFullPageIsntTheItemCap(t *testing.T) {
	for _, dropped := range []int{0, -3} {
		f := newFixture(t)
		extractPage(f, []any{[]any{"a", "b"}}, map[string]any{"full": true, "dropped": dropped})
		out, err := f.extract(`{"rows": ["tr"]}`)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "Lists stop") || !strings.Contains(out, "The values reached 100 kB in all") {
			t.Errorf("dropped %d:\n%s", dropped, out)
		}
	}
}

// TestExtractScrubsBeforeTheCut: a filled secret across the 1,000th
// character is hidden whole, not cut into a part that shows.
func TestExtractScrubsBeforeTheCut(t *testing.T) {
	f := newFixture(t)
	const secret = "Hunter2-Correct-Horse-Battery"
	if err := f.m.RegisterSecret(f.sess.ID, secret); err != nil {
		t.Fatal(err)
	}
	extractPage(f, []any{strings.Repeat("v", maxExtractValue-10) + secret + " and more"}, nil)
	out, err := f.extract(`{"long": "p"}`)
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ Long string }
	if err := json.Unmarshal([]byte(envelope(t, out).content), &v); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, secret[:9]) || !strings.HasSuffix(v.Long, scrub.Hidden+"…") || len([]rune(v.Long)) > maxExtractValue {
		t.Errorf("%d characters, ending %q", len([]rune(v.Long)), v.Long[max(0, len(v.Long)-40):])
	}
}

// TestExtractScrubsOnlyItsProfile: a secret filled in another profile's
// browser isn't hidden here, which would tell the agent that text on this
// page is that profile's secret; this profile's is.
func TestExtractScrubsOnlyItsProfile(t *testing.T) {
	f := newFixture(t)
	other, _, err := f.m.Start(context.Background(), "shot", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.RegisterSecret(other.ID, "Other-Profile-Secret"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RegisterSecret(f.sess.ID, "This-Profile-Secret"); err != nil {
		t.Fatal(err)
	}
	extractPage(f, []any{"Other-Profile-Secret", "This-Profile-Secret"}, nil)
	out, err := f.extract(`{"a": "p", "b": "q"}`)
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ A, B string }
	if err := json.Unmarshal([]byte(envelope(t, out).content), &v); err != nil || v.A != "Other-Profile-Secret" || v.B != scrub.Hidden {
		t.Errorf("%v: %+v", err, v)
	}
}
