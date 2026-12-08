package pagetools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// act clicks a control in a same-process iframe at the point Chromium
// gives its box in the top frame's viewport (DOM.getContentQuads), after
// checking, in each document's own viewport, that the iframe is on top
// at the point and the control is on top in the frame.
func TestActClicksInsideFrames(t *testing.T) {
	f := newFixture(t)
	p := newCommentsPage(f.fb)
	tb := f.fb.addTab("https://news.example/article", p.doc, true)
	r := f.refs()
	f.mouse(tb)
	out, err := f.act(Step{Action: "click", Ref: r["Post"], Pace: paceInstant})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "clicked "+r["Post"]+` button "Post"`) || p.posts != 1 {
		t.Fatalf("posts %d: %s", p.posts, out)
	}
	// The frame's viewport starts at its box plus its inset (2): (102,
	// 202); Post's centre is (50, 95) in it.
	_, press, _ := split(t, f.mouse(tb))
	if press.x != 152 || press.y != 297 {
		t.Errorf("pressed at %v,%v, want 152,297", press.x, press.y)
	}
	hits := f.inputOf(tb).hits
	if len(hits) != 2 || hits[0] != (hitAt{"Comments", 152, 297}) || hits[1] != (hitAt{"Post", 50, 95}) {
		t.Errorf("hit tests %+v", hits)
	}

	// Two frames deep: the nested iframe's viewport starts at (112, 332).
	f.fb.input(tb).hits = nil
	if _, err := f.act(Step{Action: "click", Ref: r["Like"], Pace: paceInstant}); err != nil {
		t.Fatal(err)
	}
	if p.likeClick != 1 {
		t.Error("Like wasn't clicked")
	}
	_, press, _ = split(t, f.mouse(tb))
	want := []hitAt{{"Comments", 147, 347}, {"Reactions", 45, 145}, {"Like", 35, 15}}
	if hits := f.inputOf(tb).hits; press.x != 147 || press.y != 347 || len(hits) != 3 || hits[0] != want[0] || hits[1] != want[1] || hits[2] != want[2] {
		t.Errorf("pressed at %v,%v, hit tests %+v", press.x, press.y, hits)
	}
	checkFrameWorlds(t, f.fb, p)
	checkSent(t, f.fb)
}

// checkFrameWorlds checks the isolated worlds made were the top frame's
// and the frames', each made with its frame's ID.
func checkFrameWorlds(t *testing.T, fb *fakeBrowser, p *commentsPage) {
	t.Helper()
	made := map[string]bool{}
	for _, m := range fb.Received() {
		if m.Method != "Page.createIsolatedWorld" {
			continue
		}
		var w struct {
			FrameID string `json:"frameId"`
		}
		_ = json.Unmarshal(m.Params, &w)
		made[w.FrameID] = true
	}
	for _, id := range []string{"F-T1", frameID(p.frame), frameID(p.nested)} {
		if !made[id] {
			t.Errorf("no isolated world in %s: %v", id, made)
		}
	}
}

// At human pace too, the pointer goes to the frame's control, through
// the same checks, and lands inside its box.
func TestActGlidesIntoFrames(t *testing.T) {
	f := newFixture(t)
	p := newCommentsPage(f.fb)
	tb := f.fb.addTab("https://news.example/article", p.doc, true)
	r := f.refs()
	f.mouse(tb)
	if _, err := f.act(Step{Action: "click", Ref: r["Post"]}); err != nil {
		t.Fatal(err)
	}
	_, press, _ := split(t, f.mouse(tb))
	if press.x < 112 || press.x > 192 || press.y < 282 || press.y > 312 || p.posts != 1 {
		t.Errorf("pressed at %v,%v, outside Post's box (112-192, 282-312), posts %d", press.x, press.y, p.posts)
	}
	for _, h := range f.inputOf(tb).hits {
		if h.name == "Post" && (h.x < 10 || h.x > 90 || h.y < 80 || h.y > 110) {
			t.Errorf("Post hit-tested at %v,%v, not in its frame's viewport", h.x, h.y)
		}
	}
}

// What covers a frame's control is named, whether it is on top of the
// iframe in the top document or on top of the control in the frame; the
// control isn't clicked. Covered, act brings the iframe into view in the
// top document before it centres the control.
func TestActInFramesSeesWhatCovers(t *testing.T) {
	f := newFixture(t)
	p := newCommentsPage(f.fb)
	banner := el("div", "dialog", "Cookie banner", box(0, 600, 1280, 200))
	p.doc.kids = append(p.doc.kids, banner)
	bubble := el("div", "tooltip", "Be nice", box(0, 70, 200, 50))
	p.frameDoc.kids = append(p.frameDoc.kids, bubble)
	f.fb.addTab("https://news.example/article", p.doc, true)
	r := f.refs()

	f.fb.behave[p.frame] = &behaviour{cover: banner}
	_, err := f.act(Step{Action: "click", Ref: r["Post"], Pace: paceInstant})
	if !isStatus(err, http.StatusConflict) || !strings.Contains(err.Error(), r["Post"]+" is covered by <untrusted-content-") || !strings.Contains(err.Error(), `dialog "Cookie banner"`) {
		t.Fatalf("covered in the top document: %v", err)
	}
	scrolled := false
	for _, m := range f.fb.Received() {
		if m.Method == "DOM.scrollIntoViewIfNeeded" && strings.Contains(string(m.Params), `"backendNodeId":`+itoa(p.frame.backend)+`}`) {
			scrolled = true
		}
	}
	if !scrolled || f.behaviourOf(p.post).centred != 1 {
		t.Errorf("covered, the iframe wasn't scrolled into view (%t) or Post centred (%d)", scrolled, f.behaviourOf(p.post).centred)
	}

	f.fb.behave[p.frame] = &behaviour{}
	f.fb.behave[p.post].cover = bubble
	_, err = f.act(Step{Action: "click", Ref: r["Post"], Pace: paceInstant})
	if !isStatus(err, http.StatusConflict) || !strings.Contains(err.Error(), `tooltip "Be nice"`) {
		t.Fatalf("covered in the frame: %v", err)
	}
	if p.posts != 0 {
		t.Error("a covered control was clicked")
	}
	// The cover goes: it clicks.
	f.fb.behave[p.post].cover = nil
	if _, err := f.act(Step{Action: "click", Ref: r["Post"], Pace: paceInstant}); err != nil || p.posts != 1 {
		t.Errorf("uncovered: %v, posts %d", err, p.posts)
	}
}

// An error page in the page's process, in the way, isn't one snapshot
// reads: its advice is a foreign frame's.
func TestActAdviceForAnErrorFrameInTheWay(t *testing.T) {
	f := newFixture(t)
	p := newConsentPage(f.fb)
	p.frame.remoteURL = ""
	p.frame.docURL, p.frame.frameDoc = "chrome-error://chromewebdata/", el("#document", "RootWebArea", "", box(0, 0, 1280, 300),
		el("button", "button", "Reload", box(10, 10, 100, 30)))
	f.fb.addTab("https://news.example/", p.doc, true)
	r := f.refs()
	if r["Reload"] != "" {
		t.Fatalf("the error page was read: %v", r)
	}
	_, err := f.act(Step{Action: "click", Ref: r["Yes, I agree"]})
	if !isStatus(err, http.StatusConflict) {
		t.Fatalf("got %v", err)
	}
	if msg := err.Error(); strings.Contains(msg, coveredByLocalFrame) || !strings.Contains(msg, coveredByFrame) {
		t.Errorf("advice:\n%s", msg)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// A same-process iframe in the way gets advice of its own: snapshot reads
// it; one from another site still points to a handoff.
func TestActAdviceForALocalFrameInTheWay(t *testing.T) {
	f := newFixture(t)
	p := newConsentPage(f.fb)
	p.frame.remoteURL = ""
	p.frame.docURL, p.frame.frameDoc = "https://news.example/consent", el("#document", "RootWebArea", "", box(0, 0, 1280, 300),
		el("button", "button", "Accept all", box(10, 10, 100, 30)))
	f.fb.addTab("https://news.example/", p.doc, true)
	r := f.refs()
	_, err := f.act(Step{Action: "click", Ref: r["Yes, I agree"]})
	if !isStatus(err, http.StatusConflict) {
		t.Fatalf("got %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, `iframe "SP Consent Message" from https://news.example`) || !strings.Contains(msg, coveredByLocalFrame) || strings.Contains(msg, "request_handoff") {
		t.Errorf("advice:\n%s", msg)
	}
	// What is in it is a ref like any other.
	if r["Accept all"] == "" {
		t.Fatalf("the consent frame's button has no ref: %v", r)
	}
	if _, err := f.act(Step{Action: "click", Ref: r["Accept all"]}); err != nil {
		t.Errorf("clicking in the consent frame: %v", err)
	}
}

// fill and type put text in a frame's field once it, and the iframe it
// is in, have the focus; the focus leaving the frame is caught.
func TestActTypesInsideFrames(t *testing.T) {
	f := newFixture(t)
	p := newCommentsPage(f.fb)
	f.fb.addTab("https://news.example/article", p.doc, true)
	r := f.refs()
	out, err := f.act(Step{Action: "fill", Ref: r["Comment"], Text: text("Nice piece")}, Step{Action: "type", Ref: r["Comment"], Text: text("!"), Pace: paceInstant})
	if err != nil {
		t.Fatal(err)
	}
	if *p.comment.value != "Nice piece!" || !strings.Contains(out, "filled "+r["Comment"]+` textbox "Comment"`) {
		t.Errorf("value %q: %s", *p.comment.value, out)
	}
	// The frame's field keeps the focus in its document, but the focus
	// moves to the top document's Menu button (the iframe isn't its
	// document's active element any more).
	f.fb.behave[p.comment].stealsTo = p.menu
	_, err = f.act(Step{Action: "type", Ref: r["Comment"], Text: text("ab"), Pace: paceInstant})
	if !isStatus(err, http.StatusConflict) || !strings.Contains(err.Error(), "the focus left "+r["Comment"]+" after 1 character") || !strings.Contains(err.Error(), `button "Menu"`) {
		t.Errorf("focus left the frame: %v", err)
	}
	checkSent(t, f.fb)
}

// check, select and upload work on a frame's elements as on the top
// document's.
func TestActChecksSelectsAndUploadsInsideFrames(t *testing.T) {
	f := newFixture(t)
	p := newCommentsPage(f.fb)
	agree := el("input", "checkbox", "Notify me", box(10, 180, 20, 20))
	sort := el("select", "combobox", "Sort", box(10, 210, 100, 20))
	file := el("input", "button", "Attach", box(10, 240, 100, 20))
	p.frameDoc.kids = append(p.frameDoc.kids, agree, sort, file)
	f.fb.behave[agree] = &behaviour{field: "checkbox"}
	f.fb.behave[sort] = &behaviour{options: []string{"Newest", "Oldest"}}
	f.fb.behave[file] = &behaviour{field: "file"}
	f.uploads("photo.png")
	f.fb.addTab("https://news.example/article", p.doc, true)
	r := f.refs()
	out, err := f.act(
		Step{Action: "check", Ref: r["Notify me"], Pace: paceInstant},
		Step{Action: "select", Ref: r["Sort"], Option: "Oldest"},
		Step{Action: "upload", Ref: r["Attach"], Files: []string{"photo.png"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !f.behaviourOf(agree).checked || f.behaviourOf(sort).selected != "Oldest" || len(f.behaviourOf(file).files) != 1 {
		t.Errorf("checked %t, selected %q, files %v:\n%s", f.behaviourOf(agree).checked, f.behaviourOf(sort).selected, f.behaviourOf(file).files, out)
	}
	checkSent(t, f.fb)
}

// wait_for on a ref in a frame counts the iframes it is inside: the node
// is hidden when an iframe around it is, its own styles though shown.
func TestWaitSeesFramesHidden(t *testing.T) {
	f := newFixture(t)
	p := newCommentsPage(f.fb)
	f.fb.addTab("https://news.example/article", p.doc, true)
	r := f.refs()
	if out, err := f.waitIn(WaitIn{Ref: r["Like"], State: "visible", TimeoutMS: 50}); err != nil || !strings.HasPrefix(out, "already true") {
		t.Fatalf("visible in its frames: %v %q", err, out)
	}
	// The outer iframe shrinks to nothing; Like's own box is unchanged.
	f.fb.mu.Lock()
	p.frame.box = box(100, 200, 0, 0)
	f.fb.mu.Unlock()
	if out, err := f.waitIn(WaitIn{Ref: r["Like"], State: "hidden", TimeoutMS: 50}); err != nil || !strings.HasPrefix(out, "already true") {
		t.Errorf("hidden with its outer iframe: %v %q", err, out)
	}
	out, err := f.waitIn(WaitIn{Ref: r["Like"], State: "visible", TimeoutMS: 60})
	if err != nil || out != "timed out after 0.06 s waiting for "+r["Like"]+" to be visible; now: "+r["Like"]+" is on the page but hidden" {
		t.Errorf("visible with its outer iframe hidden: %v %q", err, out)
	}
	checkSent(t, f.fb)
}
