package pagetools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/cdp"
	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

// inspectDevToolsAllowList adds DOMDebugger.getEventListeners to the standard
// page-tools allow-list for opted-in debugging profiles only.
var inspectDevToolsAllowList = cdp.NewAllowList("inspect devtools",
	append(toolsAllowList.Methods(), "DOMDebugger.getEventListeners")...,
)

const (
	// maxInspectListeners caps how many distinct direct listener entries
	// browser_inspect prints on opted-in profiles.
	maxInspectListeners = 20

	// inspectListenersDelegationNote explains direct-listener scope after the
	// untrusted fence on opted-in profiles.
	inspectListenersDelegationNote = "Direct element listeners only: handlers delegated to ancestors, document, or window and native element actions are not listed."
)

// InspectIn names one element using the same address as an act step.
// Properties is optional and requires DevTools enabled on the profile.
type InspectIn struct {
	Ref        string   `json:"ref,omitempty"`
	Target     string   `json:"target,omitempty"`
	Properties []string `json:"properties,omitempty"`
}

func (in InspectIn) validate() error {
	if (in.Ref == "") == (in.Target == "") {
		return &Error{Status: 400, Msg: "give exactly one of ref or target"}
	}
	if _, err := validateInspectProperties(in.Properties); err != nil {
		return err
	}
	if in.Ref != "" {
		if !refPattern.MatchString(in.Ref) {
			return &Error{Status: 400, Msg: "use a page ref from snapshot or find"}
		}
		return nil
	}
	_, err := parseTarget(in.Target)
	return err
}

// Inspect reads the current geometry without scrolling, focusing or clicking.
// On profiles with DevTools enabled, it also reports box-model dimensions,
// computed styles, matched CSS rules and cascade analysis, flex/grid facts,
// clipping and stacking ancestors, and bounded direct event listeners with
// available script locations.
func (t *Tools) Inspect(ctx context.Context, s sessions.Session, who Caller, in InspectIn) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	requestedProps, err := validateInspectProperties(in.Properties)
	if err != nil {
		return "", err
	}
	if len(requestedProps) > 0 {
		if s.Mode != profiles.ModeAPI {
			return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
		}
		if !t.devToolsEnabled(ctx, s.Profile) {
			return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
		}
	}
	devTools := t.devToolsEnabled(ctx, s.Profile)
	allow := toolsAllowList
	if devTools {
		allow = cdp.WithInspectCSS(inspectDevToolsAllowList)
	}
	return t.runPage(ctx, s, who, allow, func(c *call) (string, error) {
		ctx := c.lease.Ctx
		ref := in.Ref
		if in.Target != "" {
			var err error
			ref, err = c.resolveTarget(ctx, in.Target)
			if err != nil {
				return "", err
			}
		}
		n, err := c.resolve(ctx, ref)
		if err != nil {
			return "", err
		}
		if devTools && !t.devToolsEnabled(ctx, s.Profile) {
			if len(requestedProps) > 0 {
				return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
			}
			devTools = false
		}
		return c.inspect(ctx, n, devTools, requestedProps)
	})
}

// Read only fixed state and computed keywords in the isolated world. Never
// serialize the element, its attributes, its text or a field's value.
const jsInspect = `/*bp:inspect*/ function(){
 const style = getComputedStyle(this);
 const disabled = this.matches(':disabled') || !!this.closest('[aria-disabled="true" i],[inert]');
 const readOnly = this.matches('input[readonly],textarea[readonly],[aria-readonly="true" i]');
 const text = this.matches('textarea') || (this.localName === 'input' &&
   ['text','search','email','tel','url','password','number'].includes(this.type));
 return {disabled, readOnly, editable: !disabled && !readOnly && (text || this.isContentEditable),
   visibility: style.visibility, pointerEvents: style.pointerEvents};
}`

// Read fixed state, computed style keywords, booleans, finite layout metrics,
// flex/grid facts, and clipping/stacking ancestor metadata in the isolated
// world on DevTools-enabled profiles. Never return handler source, text, or
// element values, and never focus, scroll or mutate the DOM.
const jsInspectDevTools = `/*bp:inspect-devtools*/ function(){
 const doc = this.ownerDocument;
 const win = doc && doc.defaultView;
 const gcs = (win && typeof win.getComputedStyle === 'function') ? el => win.getComputedStyle(el) : getComputedStyle;
 const style = gcs(this);
 const disabled = this.matches(':disabled') || !!this.closest('[aria-disabled="true" i],[inert]');
 const readOnly = this.matches('input[readonly],textarea[readonly],[aria-readonly="true" i]');
 const text = this.matches('textarea') || (this.localName === 'input' &&
   ['text','search','email','tel','url','password','number'].includes(this.type));
 const editable = !disabled && !readOnly && (text || this.isContentEditable);
 const op = parseFloat(style.opacity);
 const opacity = Number.isFinite(op) ? op : null;
 const cleanZ = s => {
   const z = (s.zIndex || '').trim().toLowerCase();
   return z === 'auto' || /^-?\d+$/.test(z) ? z : 'other';
 };
 const zIndex = cleanZ(style);
 const rawCursor = (style.cursor || '').trim().toLowerCase();
 const cursor = rawCursor.includes('url(') ? 'custom' : rawCursor;
 const transformed = !!style.transform && style.transform !== 'none';
 const clipped = (!!style.clipPath && style.clipPath !== 'none') || (!!style.clip && style.clip !== 'auto');
 const checkVis = typeof Element !== 'undefined' && Element.prototype && typeof Element.prototype.checkVisibility === 'function'
   ? Element.prototype.checkVisibility : null;
 let visible = null, opacityVisible = null;
 if (checkVis) {
   try {
     visible = !!checkVis.call(this, {checkVisibilityCSS: true, visibilityProperty: true, contentVisibilityAuto: true});
     opacityVisible = !!checkVis.call(this, {checkOpacity: true, opacityProperty: true, checkVisibilityCSS: true, visibilityProperty: true, contentVisibilityAuto: true});
   } catch (e) {}
 }
 const num = v => (typeof v === 'number' && Number.isFinite(v) && v >= 0) ? Math.round(v) : 0;
 const px = v => { const f = parseFloat(v); return Number.isFinite(f) ? f : 0; };
 const rects = this.getClientRects ? this.getClientRects().length : 0;
 const cw = num(this.clientWidth), ch = num(this.clientHeight);
 const sw = num(this.scrollWidth), sh = num(this.scrollHeight);
 const ox = style.overflowX || '', oy = style.overflowY || '';
 const scrollable = ((ox === 'auto' || ox === 'scroll') && sw > cw) ||
   ((oy === 'auto' || oy === 'scroll') && sh > ch);
 const r = this.getBoundingClientRect();
 const hasArea = r.width > 0 && r.height > 0;
 const inFrameViewport = !!(win && hasArea &&
   r.left < win.innerWidth && r.right > 0 && r.top < win.innerHeight && r.bottom > 0);
 const parentOf = el => {
   let p = el.parentElement;
   if (!p) {
     const root = el.getRootNode ? el.getRootNode() : null;
     p = (root && root.host) ? root.host : null;
   }
   return (p && p.nodeType === 1) ? p : null;
 };
 const descOf = el => {
   let d = (el.localName || 'element').toLowerCase();
   if (typeof el.id === 'string' && el.id) d += '#' + el.id.slice(0, 512);
   if (el.classList && el.classList.length > 0) {
     const n = Math.min(el.classList.length, 2);
     for (let i = 0; i < n; i++) d += '.' + String(el.classList[i]).slice(0, 256);
   }
   return d;
 };
 const docEl = doc && doc.documentElement;
 let docOrigin = '';
 try { if (doc && doc.location && doc.location.origin) docOrigin = String(doc.location.origin); } catch (e) {}
 let activeAnimations = false;
 try { if (typeof this.getAnimations === 'function') activeAnimations = this.getAnimations().length > 0; } catch (e) {}
 // Layout parent (skipping display: contents).
 let lp = null, lps = null;
 {
   let cur = this, hops = 0;
   while (cur && hops < 16) {
     hops++;
     cur = parentOf(cur);
     if (!cur) break;
     const cs = gcs(cur);
     if (cs.display === 'contents') continue;
     lp = cur;
     lps = cs;
     break;
   }
 }
 let flexContainer = null;
 if (style.display === 'flex' || style.display === 'inline-flex') {
   flexContainer = {
     direction: style.flexDirection || '',
     wrap: style.flexWrap || '',
     justifyContent: style.justifyContent || '',
     alignItems: style.alignItems || '',
     alignContent: style.alignContent || '',
     rowGap: style.rowGap || '',
     columnGap: style.columnGap || ''
   };
 }
 let flexItem = null;
 if (lps && (lps.display === 'flex' || lps.display === 'inline-flex')) {
   flexItem = {
     parentDisplay: lps.display || '',
     parentDirection: lps.flexDirection || '',
     parentWrap: lps.flexWrap || '',
     parentJustify: lps.justifyContent || '',
     parentAlign: lps.alignItems || '',
     outOfFlow: style.position === 'absolute' || style.position === 'fixed',
     grow: style.flexGrow || '',
     shrink: style.flexShrink || '',
     basis: style.flexBasis || '',
     alignSelf: style.alignSelf || '',
     order: style.order || '',
     minWidth: style.minWidth || '',
     minHeight: style.minHeight || ''
   };
 }
 let gridContainer = null;
 if (style.display === 'grid' || style.display === 'inline-grid') {
   gridContainer = {
     templateColumns: style.gridTemplateColumns || '',
     templateRows: style.gridTemplateRows || '',
     autoFlow: style.gridAutoFlow || '',
     rowGap: style.rowGap || '',
     columnGap: style.columnGap || '',
     justifyItems: style.justifyItems || '',
     alignItems: style.alignItems || '',
     justifyContent: style.justifyContent || '',
     alignContent: style.alignContent || ''
   };
 }
 let gridItem = null;
 if (lps && (lps.display === 'grid' || lps.display === 'inline-grid')) {
   gridItem = {
     parentDisplay: lps.display || '',
     parentColumns: lps.gridTemplateColumns || '',
     parentRows: lps.gridTemplateRows || '',
     parentRowGap: lps.rowGap || '',
     parentColGap: lps.columnGap || '',
     outOfFlow: style.position === 'absolute' || style.position === 'fixed',
     colStart: style.gridColumnStart || '',
     colEnd: style.gridColumnEnd || '',
     rowStart: style.gridRowStart || '',
     rowEnd: style.gridRowEnd || '',
     justifySelf: style.justifySelf || '',
     alignSelf: style.alignSelf || '',
     order: style.order || ''
   };
 }
 let ancestorClip = 'none';
 const clipAncestors = [];
 let clipAncestorsMore = 0;
 if (hasArea) {
   const body = doc && doc.body;
   const absOff = el => {
     const o = el && el.offsetParent ? el.offsetParent : null;
     return (o && o !== body) ? o : null;
   };
   let mode = style.position || 'static';
   let offParent = mode === 'absolute' ? absOff(this) : null;
   let cur = this, steps = 0;
   while (cur && steps < 64) {
     steps++;
     cur = parentOf(cur);
     if (!cur || (docEl && cur === docEl)) break;
     const ps = gcs(cur);
     if (mode === 'absolute' || mode === 'fixed') {
       const cb = (ps.transform && ps.transform !== 'none') ||
         (ps.filter && ps.filter !== 'none') ||
         (ps.backdropFilter && ps.backdropFilter !== 'none') ||
         (ps.perspective && ps.perspective !== 'none') ||
         (ps.contain && /\b(paint|layout|strict|content)\b/.test(ps.contain)) ||
         (ps.willChange && /(?:^|[,\s])(transform|perspective|filter|backdrop-filter|contain)(?:$|[,\s])/i.test(ps.willChange));
       const contained = mode === 'fixed'
         ? cb
         : (cur === offParent || (ps.position && ps.position !== 'static') || cb);
       if (!contained) continue;
     }
     const hasClipPath = (!!ps.clipPath && ps.clipPath !== 'none') || (!!ps.clip && ps.clip !== 'auto');
     const hasContainPaint = !!(ps.contain && /\b(paint|strict|content)\b/.test(ps.contain));
     const cx = hasContainPaint || ps.overflowX === 'hidden' || ps.overflowX === 'clip' || ps.overflowX === 'scroll' || ps.overflowX === 'auto';
     const cy = hasContainPaint || ps.overflowY === 'hidden' || ps.overflowY === 'clip' || ps.overflowY === 'scroll' || ps.overflowY === 'auto';
     if (cx || cy || hasClipPath) {
       const pr = cur.getBoundingClientRect();
       const pl = pr.left + px(ps.borderLeftWidth);
       const pt = pr.top + px(ps.borderTopWidth);
       const prr = pr.right - px(ps.borderRightWidth);
       const pb = pr.bottom - px(ps.borderBottomWidth);
       let extent = '';
       if ((cx && (prr <= pl || r.right <= pl || r.left >= prr)) ||
           (cy && (pb <= pt || r.bottom <= pt || r.top >= pb))) {
         extent = 'full';
         ancestorClip = 'full';
       } else if ((cx && (r.left < pl || r.right > prr)) ||
           (cy && (r.top < pt || r.bottom > pb))) {
         extent = 'partial';
         if (ancestorClip !== 'full') ancestorClip = 'partial';
       } else if (hasClipPath) {
         extent = 'possible';
       }
       if (extent) {
         if (clipAncestors.length < 6) {
           clipAncestors.push({
             desc: descOf(cur),
             overflowX: ps.overflowX || '',
             overflowY: ps.overflowY || '',
             clipPath: hasClipPath,
             containPaint: hasContainPaint,
             clip: extent,
             x: pr.left, y: pr.top, w: pr.width, h: pr.height
           });
         } else {
           clipAncestorsMore++;
         }
       }
     }
     mode = ps.position || 'static';
     offParent = mode === 'absolute' ? absOff(cur) : null;
   }
 }
 const stackReasons = (el, s, parentDisp) => {
   const out = [];
   if (docEl && el === docEl) return ['root'];
   const pos = s.position || 'static';
   const zi = cleanZ(s);
   const zNum = zi !== 'auto' && zi !== 'other';
   if ((pos === 'relative' || pos === 'absolute') && zNum) out.push('position+z-index');
   if (pos === 'fixed' || pos === 'sticky') out.push('position=' + pos);
   if ((parentDisp === 'flex' || parentDisp === 'inline-flex') && zNum) out.push('flex-item+z-index');
   if ((parentDisp === 'grid' || parentDisp === 'inline-grid') && zNum) out.push('grid-item+z-index');
   const opv = parseFloat(s.opacity);
   if (Number.isFinite(opv) && opv < 1) out.push('opacity');
   if (s.mixBlendMode && s.mixBlendMode !== 'normal') out.push('mix-blend-mode');
   if (s.transform && s.transform !== 'none') out.push('transform');
   if ((s.scale && s.scale !== 'none') || (s.rotate && s.rotate !== 'none') || (s.translate && s.translate !== 'none')) out.push('individual-transform');
   if (s.filter && s.filter !== 'none') out.push('filter');
   if (s.backdropFilter && s.backdropFilter !== 'none') out.push('backdrop-filter');
   if (s.perspective && s.perspective !== 'none') out.push('perspective');
   if (s.clipPath && s.clipPath !== 'none') out.push('clip-path');
   if ((s.maskImage && s.maskImage !== 'none') || (s.webkitMaskImage && s.webkitMaskImage !== 'none')) out.push('mask');
   if (s.isolation === 'isolate') out.push('isolation');
   if (s.contain && /\b(layout|paint|strict|content)\b/.test(s.contain)) out.push('contain');
   if (s.containerType && /\b(size|inline-size)\b/.test(s.containerType)) out.push('container-type');
   if (s.willChange && /(?:^|[,\s])(opacity|transform|scale|rotate|translate|filter|backdrop-filter|perspective|clip-path|mask|isolation|z-index|contain|mix-blend-mode)(?:$|[,\s])/i.test(s.willChange)) out.push('will-change');
   if (s.contentVisibility === 'auto' || s.contentVisibility === 'hidden') out.push('content-visibility');
   try { if (el.matches(':modal,:popover-open')) out.push('top-layer'); } catch (e) {}
   return out;
 };
 const selfReasons = stackReasons(this, style, lps ? lps.display : '');
 const selfStacking = {creates: selfReasons.length > 0, zIndex, position: style.position || 'static', reasons: selfReasons};
 const stackAncestors = [];
 let stackAncestorsMore = 0;
 {
   let cur = this, steps = 0;
   while (cur && steps < 64) {
     steps++;
     cur = parentOf(cur);
     if (!cur) break;
     const cs = gcs(cur);
     const gp = parentOf(cur);
     const gpDisp = gp ? (gcs(gp).display || '') : '';
     const reasons = stackReasons(cur, cs, gpDisp);
     if (reasons.length > 0) {
       if (stackAncestors.length < 8) {
         stackAncestors.push({desc: descOf(cur), zIndex: cleanZ(cs), position: cs.position || 'static', reasons});
       } else {
         stackAncestorsMore++;
       }
     }
   }
 }
 return {disabled, readOnly, editable, visibility: style.visibility, pointerEvents: style.pointerEvents,
   display: style.display, opacity, position: style.position, zIndex, overflowX: ox, overflowY: oy,
   cursor, contentVisibility: style.contentVisibility || '', transformed, clipped,
   visible, opacityVisible, rects, clientWidth: cw, clientHeight: ch, scrollWidth: sw, scrollHeight: sh,
   scrollable, ancestorClip, inFrameViewport,
   docOrigin, boxSizing: style.boxSizing || '', activeAnimations,
   padTop: px(style.paddingTop), padRight: px(style.paddingRight), padBottom: px(style.paddingBottom), padLeft: px(style.paddingLeft),
   borderTop: px(style.borderTopWidth), borderRight: px(style.borderRightWidth), borderBottom: px(style.borderBottomWidth), borderLeft: px(style.borderLeftWidth),
   marginTop: px(style.marginTop), marginRight: px(style.marginRight), marginBottom: px(style.marginBottom), marginLeft: px(style.marginLeft),
   flexContainer, flexItem, gridContainer, gridItem,
   clipAncestors, clipAncestorsMore, selfStacking, stackAncestors, stackAncestorsMore};
}`

type inspectState struct {
	Disabled           bool                   `json:"disabled"`
	ReadOnly           bool                   `json:"readOnly"`
	Editable           bool                   `json:"editable"`
	Visibility         string                 `json:"visibility"`
	PointerEvents      string                 `json:"pointerEvents"`
	Display            string                 `json:"display"`
	Opacity            *float64               `json:"opacity"`
	Position           string                 `json:"position"`
	ZIndex             string                 `json:"zIndex"`
	OverflowX          string                 `json:"overflowX"`
	OverflowY          string                 `json:"overflowY"`
	Cursor             string                 `json:"cursor"`
	ContentVisibility  string                 `json:"contentVisibility"`
	Transformed        bool                   `json:"transformed"`
	Clipped            bool                   `json:"clipped"`
	Visible            *bool                  `json:"visible"`
	OpacityVisible     *bool                  `json:"opacityVisible"`
	Rects              int                    `json:"rects"`
	ClientWidth        int                    `json:"clientWidth"`
	ClientHeight       int                    `json:"clientHeight"`
	ScrollWidth        int                    `json:"scrollWidth"`
	ScrollHeight       int                    `json:"scrollHeight"`
	Scrollable         bool                   `json:"scrollable"`
	AncestorClip       string                 `json:"ancestorClip"`
	InFrameViewport    bool                   `json:"inFrameViewport"`
	DocOrigin          string                 `json:"docOrigin"`
	BoxSizing          string                 `json:"boxSizing"`
	ActiveAnimations   bool                   `json:"activeAnimations"`
	PadTop             float64                `json:"padTop"`
	PadRight           float64                `json:"padRight"`
	PadBottom          float64                `json:"padBottom"`
	PadLeft            float64                `json:"padLeft"`
	BorderTop          float64                `json:"borderTop"`
	BorderRight        float64                `json:"borderRight"`
	BorderBottom       float64                `json:"borderBottom"`
	BorderLeft         float64                `json:"borderLeft"`
	MarginTop          float64                `json:"marginTop"`
	MarginRight        float64                `json:"marginRight"`
	MarginBottom       float64                `json:"marginBottom"`
	MarginLeft         float64                `json:"marginLeft"`
	FlexContainer      *inspectFlexContainer  `json:"flexContainer"`
	FlexItem           *inspectFlexItem       `json:"flexItem"`
	GridContainer      *inspectGridContainer  `json:"gridContainer"`
	GridItem           *inspectGridItem       `json:"gridItem"`
	ClipAncestors      []inspectClipAncestor  `json:"clipAncestors"`
	ClipAncestorsMore  int                    `json:"clipAncestorsMore"`
	SelfStacking       *inspectStackingInfo   `json:"selfStacking"`
	StackAncestors     []inspectStackAncestor `json:"stackAncestors"`
	StackAncestorsMore int                    `json:"stackAncestorsMore"`
}

type inspectBox struct{ left, top, right, bottom float64 }

// CDP gives top-level viewport coordinates even for same-process frames.
func boundsOf(quads [][]float64) (inspectBox, bool) {
	var b inspectBox
	found := false
	for _, q := range quads {
		if len(q) != 8 || area(q) == 0 {
			continue
		}
		if !found {
			b = inspectBox{q[0], q[1], q[0], q[1]}
			found = true
		}
		for i := 0; i < 8; i += 2 {
			b.left = math.Min(b.left, q[i])
			b.right = math.Max(b.right, q[i])
			b.top = math.Min(b.top, q[i+1])
			b.bottom = math.Max(b.bottom, q[i+1])
		}
	}
	return b, found
}

func (c *call) inspect(ctx context.Context, n *node, devTools bool, requestedProps []string) (string, error) {
	var view struct{ W, H float64 }
	if err := c.eval(ctx, "({w:innerWidth,h:innerHeight})", &view); err != nil {
		return "", err
	}
	var state inspectState
	fn := jsInspect
	if devTools {
		fn = jsInspectDevTools
	}
	if err := c.callOn(ctx, n.obj, fn, nil, &state); err != nil {
		return "", err
	}
	scrub := c.scrubProfile()
	n.name = scrub(fence.StripInvisible(scrub(n.name)))
	body := fmt.Sprintf("%s\ndisabled=%t readonly=%t editable=%t\nvisibility=%s pointer-events=%s",
		n.echo(), state.Disabled, state.ReadOnly, state.Editable,
		cleanVisibility(state.Visibility), cleanPointerEvents(state.PointerEvents))
	quads, err := c.contentQuads(ctx, n)
	if err != nil {
		return "", err
	}
	box, ok := boundsOf(quads)
	if ok {
		intersects := box.left < view.W && box.right > 0 && box.top < view.H && box.bottom > 0
		body += fmt.Sprintf("\nbox x=%.1f y=%.1f width=%.1f height=%.1f intersects-viewport=%t", box.left, box.top, box.right-box.left, box.bottom-box.top, intersects)
	}
	x, y, point := pickQuad(quads)
	if !ok || !point {
		if !ok {
			body += "\nbox=unknown intersects-viewport=unknown"
		}
		body += "\ncenter=unknown covered=unknown"
	} else {
		body += fmt.Sprintf("\ncenter=(%.1f, %.1f) covered=", x, y)
		cover, err := c.inspectCover(ctx, n, x, y, view.W, view.H)
		if err != nil {
			return "", err
		}
		body += cover
	}
	var (
		listeners     cdp.EventListenersResult
		listenersLine string
		bm            *cdp.BoxModel
		bmAttempted   bool
		ms            *cdp.MatchedStylesResult
		scriptURLs    map[string]string
		scriptPartial bool
	)
	if devTools {
		if !c.t.devToolsEnabled(ctx, c.sess.Profile) {
			if len(requestedProps) > 0 {
				return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
			}
			devTools = false
		} else {
			listeners, listenersLine, err = c.inspectListeners(ctx, n)
			if err != nil {
				return "", err
			}
			bmAttempted = true
			bm, err = c.inspectBoxModel(ctx, n)
			if err != nil {
				return "", err
			}
			ms, err = c.inspectMatchedStyles(ctx, n, requestedProps)
			if err != nil {
				return "", err
			}
			var scriptIDs []string
			for _, l := range listeners.Listeners {
				if l.ScriptID != "" {
					scriptIDs = append(scriptIDs, l.ScriptID)
				}
			}
			if len(scriptIDs) > 0 {
				scriptURLs, scriptPartial, err = c.inspectScriptLocations(ctx, scriptIDs)
				if err != nil {
					return "", err
				}
			}
		}
	}
	var connected bool
	if err := c.callOn(ctx, n.obj, jsConnected, nil, &connected); err != nil {
		return "", err
	}
	if !connected {
		return "", errStale(n.ref)
	}
	trailer := ""
	if devTools {
		if !c.t.devToolsEnabled(ctx, c.sess.Profile) {
			if len(requestedProps) > 0 {
				return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
			}
		} else {
			body += "\n" + formatInspectDevTools(
				state, len(n.hops) > 0,
				bm, bmAttempted,
				ms, requestedProps,
				listeners, listenersLine,
				scriptURLs, scriptPartial,
				scrub,
			)
			trailer = inspectListenersDelegationNote
		}
	}
	return c.result("element inspection", body, trailer), nil
}

func (c *call) inspectListeners(ctx context.Context, n *node) (cdp.EventListenersResult, string, error) {
	lctx, cancel := context.WithTimeout(ctx, c.t.quick)
	res, err := c.tgt.EventListeners(lctx, n.obj, n.backend)
	cancel()
	var ce *cdp.Error
	switch {
	case err == nil:
		return res, "direct-listeners=" + formatListeners(res), nil
	case errors.Is(err, cdp.ErrWorldGone):
		return cdp.EventListenersResult{}, "", err
	case errors.As(err, &ce):
		return cdp.EventListenersResult{}, "direct-listeners=unavailable", nil
	default:
		return cdp.EventListenersResult{}, "", c.timedOut(ctx, err)
	}
}

func (c *call) inspectBoxModel(ctx context.Context, n *node) (*cdp.BoxModel, error) {
	bctx, cancel := context.WithTimeout(ctx, c.t.quick)
	bm, err := c.tgt.BoxModel(bctx, n.backend)
	cancel()
	var ce *cdp.Error
	switch {
	case err == nil:
		return &bm, nil
	case errors.Is(err, cdp.ErrWorldGone):
		return nil, err
	case errors.As(err, &ce):
		return nil, nil
	default:
		return nil, c.timedOut(ctx, err)
	}
}

func (c *call) inspectMatchedStyles(ctx context.Context, n *node, requested []string) (*cdp.MatchedStylesResult, error) {
	sctx, cancel := context.WithTimeout(ctx, c.t.quick)
	res, err := c.tgt.MatchedStyles(sctx, n.backend, n.obj, requested...)
	cancel()
	var ce *cdp.Error
	switch {
	case err == nil:
		return &res, nil
	case errors.Is(err, cdp.ErrWorldGone):
		return nil, err
	case errors.As(err, &ce):
		return nil, nil
	default:
		return nil, c.timedOut(ctx, err)
	}
}

func (c *call) inspectScriptLocations(ctx context.Context, scriptIDs []string) (map[string]string, bool, error) {
	sctx, cancel := context.WithTimeout(ctx, c.t.quick)
	urls, partial, err := c.tgt.ScriptLocations(sctx, scriptIDs)
	cancel()
	var ce *cdp.Error
	switch {
	case err == nil:
		return urls, partial, nil
	case errors.Is(err, cdp.ErrWorldGone):
		return nil, false, err
	case errors.As(err, &ce):
		return nil, false, nil
	default:
		return nil, false, c.timedOut(ctx, err)
	}
}

func (c *call) inspectCover(ctx context.Context, n *node, x, y, w, h float64) (string, error) {
	if x < 0 || x >= w || y < 0 || y >= h {
		return "unknown (outside viewport)", nil
	}
	hit, err := c.hitAt(ctx, n, x, y)
	if err != nil {
		return "", err
	}
	if hit.ok {
		return "false", nil
	}
	if hit.cover == "" {
		return "unknown", nil
	}
	defer c.releaseCover(ctx, hit)
	var result struct {
		Node struct {
			Backend int64 `json:"backendNodeId"`
		}
	}
	if err := c.renderer(ctx, c.t.quick, "DOM.describeNode", map[string]any{"objectId": hit.cover}, &result); err != nil {
		return "true", nil
	}
	backend := result.Node.Backend
	role, _ := c.axName(ctx, backend)
	scrub := c.scrubProfile()
	role = scrub(fence.StripInvisible(scrub(role)))
	// Only reuse a known ref. Never mint a top-document ref for an iframe node.
	for k, ref := range c.st.refs.byKey {
		if k.target == c.tgt.ID && k.backend == backend && !c.docGone(ctx, k) {
			return "true by " + role + " " + ref, nil
		}
	}
	return "true by " + role, nil
}

var (
	knownVisibility = map[string]string{
		"visible":  "visible",
		"hidden":   "hidden",
		"collapse": "collapse",
	}
	knownPointerEvents = map[string]string{
		"auto":           "auto",
		"none":           "none",
		"visiblepainted": "visiblePainted",
		"visiblefill":    "visibleFill",
		"visiblestroke":  "visibleStroke",
		"visible":        "visible",
		"painted":        "painted",
		"fill":           "fill",
		"stroke":         "stroke",
		"all":            "all",
		"bounding-box":   "bounding-box",
	}
	knownDisplay = map[string]string{
		"none":               "none",
		"block":              "block",
		"inline":             "inline",
		"inline-block":       "inline-block",
		"flex":               "flex",
		"inline-flex":        "inline-flex",
		"grid":               "grid",
		"inline-grid":        "inline-grid",
		"contents":           "contents",
		"table":              "table",
		"inline-table":       "inline-table",
		"table-row":          "table-row",
		"table-cell":         "table-cell",
		"table-row-group":    "table-row-group",
		"table-header-group": "table-header-group",
		"table-footer-group": "table-footer-group",
		"table-column":       "table-column",
		"table-column-group": "table-column-group",
		"table-caption":      "table-caption",
		"list-item":          "list-item",
		"inline-list-item":   "inline-list-item",
		"flow-root":          "flow-root",
		"ruby":               "ruby",
		"ruby-base":          "ruby-base",
		"ruby-text":          "ruby-text",
	}
	knownPosition = map[string]string{
		"static":   "static",
		"relative": "relative",
		"absolute": "absolute",
		"fixed":    "fixed",
		"sticky":   "sticky",
	}
	knownOverflow = map[string]string{
		"visible": "visible",
		"hidden":  "hidden",
		"clip":    "clip",
		"scroll":  "scroll",
		"auto":    "auto",
	}
	knownContentVisibility = map[string]string{
		"visible": "visible",
		"auto":    "auto",
		"hidden":  "hidden",
	}
	knownAncestorClip = map[string]string{
		"none":    "none",
		"partial": "partial",
		"full":    "full",
	}
	knownCursor = map[string]string{
		"auto":          "auto",
		"default":       "default",
		"none":          "none",
		"context-menu":  "context-menu",
		"help":          "help",
		"pointer":       "pointer",
		"progress":      "progress",
		"wait":          "wait",
		"cell":          "cell",
		"crosshair":     "crosshair",
		"text":          "text",
		"vertical-text": "vertical-text",
		"alias":         "alias",
		"copy":          "copy",
		"move":          "move",
		"no-drop":       "no-drop",
		"not-allowed":   "not-allowed",
		"grab":          "grab",
		"grabbing":      "grabbing",
		"e-resize":      "e-resize",
		"n-resize":      "n-resize",
		"ne-resize":     "ne-resize",
		"nw-resize":     "nw-resize",
		"s-resize":      "s-resize",
		"se-resize":     "se-resize",
		"sw-resize":     "sw-resize",
		"w-resize":      "w-resize",
		"ew-resize":     "ew-resize",
		"ns-resize":     "ns-resize",
		"nesw-resize":   "nesw-resize",
		"nwse-resize":   "nwse-resize",
		"col-resize":    "col-resize",
		"row-resize":    "row-resize",
		"all-scroll":    "all-scroll",
		"zoom-in":       "zoom-in",
		"zoom-out":      "zoom-out",
	}
)

func cleanEnum(raw string, allowed map[string]string, fallback string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "unknown"
	}
	if v, ok := allowed[s]; ok {
		return v
	}
	return fallback
}

func cleanVisibility(raw string) string    { return cleanEnum(raw, knownVisibility, "unknown") }
func cleanPointerEvents(raw string) string { return cleanEnum(raw, knownPointerEvents, "unknown") }
func cleanDisplay(raw string) string       { return cleanEnum(raw, knownDisplay, "other") }
func cleanPosition(raw string) string      { return cleanEnum(raw, knownPosition, "other") }
func cleanOverflow(raw string) string      { return cleanEnum(raw, knownOverflow, "other") }
func cleanContentVisibility(raw string) string {
	return cleanEnum(raw, knownContentVisibility, "other")
}
func cleanAncestorClip(raw string) string { return cleanEnum(raw, knownAncestorClip, "unknown") }

func cleanCursor(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "unknown"
	}
	if v, ok := knownCursor[s]; ok {
		return v
	}
	if s == "custom" || strings.Contains(s, "url(") {
		return "custom"
	}
	return "other"
}

func cleanZIndex(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "unknown"
	}
	if s == "auto" {
		return "auto"
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return "other"
	}
	return strconv.FormatInt(n, 10)
}

func formatOpacity(v *float64) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 || *v > 1 {
		return "unknown"
	}
	r := math.Round(*v*100) / 100
	if r == 0 {
		return "0"
	}
	return strconv.FormatFloat(r, 'f', -1, 64)
}

func formatOptBool(v *bool) string {
	if v == nil {
		return "unknown"
	}
	return strconv.FormatBool(*v)
}

func formatStyleLine(s inspectState) string {
	ox := cleanOverflow(s.OverflowX)
	oy := cleanOverflow(s.OverflowY)
	ov := ox
	if ox != oy {
		ov = ox + "/" + oy
	}
	return fmt.Sprintf("style display=%s opacity=%s position=%s z-index=%s overflow=%s cursor=%s content-visibility=%s transformed=%t clipped=%t",
		cleanDisplay(s.Display),
		formatOpacity(s.Opacity),
		cleanPosition(s.Position),
		cleanZIndex(s.ZIndex),
		ov,
		cleanCursor(s.Cursor),
		cleanContentVisibility(s.ContentVisibility),
		s.Transformed,
		s.Clipped,
	)
}

func formatLayoutLine(s inspectState, inIframe bool) string {
	line := fmt.Sprintf("layout visible=%s opacity-visible=%s rects=%d client=%dx%d scroll=%dx%d scrollable=%t ancestor-clip=%s",
		formatOptBool(s.Visible),
		formatOptBool(s.OpacityVisible),
		max(0, s.Rects),
		max(0, s.ClientWidth),
		max(0, s.ClientHeight),
		max(0, s.ScrollWidth),
		max(0, s.ScrollHeight),
		s.Scrollable,
		cleanAncestorClip(s.AncestorClip),
	)
	if inIframe {
		line += fmt.Sprintf(" in-iframe=true intersects-frame-viewport=%t", s.InFrameViewport)
	}
	return line
}

type listenerKey struct {
	typ        string
	useCapture bool
	once       bool
	passive    bool
}

type listenerGroup struct {
	key   listenerKey
	count int
}

func formatListeners(res cdp.EventListenersResult) string {
	groups := make([]listenerGroup, 0, len(res.Listeners))
	index := make(map[listenerKey]int, len(res.Listeners))
	for _, l := range res.Listeners {
		k := listenerKey{typ: l.Type, useCapture: l.UseCapture, once: l.Once, passive: l.Passive}
		if i, ok := index[k]; ok {
			groups[i].count++
			continue
		}
		index[k] = len(groups)
		groups = append(groups, listenerGroup{key: k, count: 1})
	}
	slices.SortFunc(groups, func(a, b listenerGroup) int {
		if c := cmp.Compare(a.key.typ, b.key.typ); c != 0 {
			return c
		}
		if c := cmpBool(a.key.useCapture, b.key.useCapture); c != 0 {
			return c
		}
		if c := cmpBool(a.key.once, b.key.once); c != 0 {
			return c
		}
		return cmpBool(a.key.passive, b.key.passive)
	})
	shown := min(len(groups), maxInspectListeners)
	parts := make([]string, 0, shown)
	for _, g := range groups[:shown] {
		parts = append(parts, formatListenerGroup(g))
	}
	out := "none"
	if len(parts) > 0 {
		out = strings.Join(parts, ", ")
	}
	var notes []string
	if more := len(groups) - shown; more > 0 {
		notes = append(notes, "+"+strconv.Itoa(more)+" more")
	}
	if res.NonStandard > 0 {
		notes = append(notes, "+"+strconv.Itoa(res.NonStandard)+" non-standard omitted")
	}
	if res.Partial {
		notes = append(notes, "truncated")
	}
	if len(notes) > 0 {
		out += " (" + strings.Join(notes, ", ") + ")"
	}
	return out
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a && b:
		return -1
	default:
		return 1
	}
}

func formatListenerGroup(g listenerGroup) string {
	var flags []string
	if g.key.useCapture {
		flags = append(flags, "capture")
	}
	if g.key.once {
		flags = append(flags, "once")
	}
	if g.key.passive {
		flags = append(flags, "passive")
	}
	s := g.key.typ
	if len(flags) > 0 {
		s += "[" + strings.Join(flags, ",") + "]"
	}
	if g.count > 1 {
		s += " x" + strconv.Itoa(g.count)
	}
	return s
}
