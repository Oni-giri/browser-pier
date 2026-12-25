package pagetools

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Oni-giri/browser-pier/internal/fence"
	"github.com/Oni-giri/browser-pier/internal/profiles"
	"github.com/Oni-giri/browser-pier/internal/sessions"
)

const (
	// MaxPerformanceObserveMS caps the optional live observation window for
	// browser_performance so calls stay short and bounded.
	MaxPerformanceObserveMS = 5000

	// maxExtraBlockingPhases caps how many additional render-blocking
	// resources (outside the top 5 slowest) get phase lines when space allows.
	maxExtraBlockingPhases = 3

	// clsGapMS and clsWindowMS define the Web Vitals CLS session window bounds.
	clsGapMS    = 1000.0
	clsWindowMS = 5000.0
)

// PerformanceIn configures browser_performance. An empty body or observe_ms 0
// reads buffered document timings and responsiveness metrics immediately,
// disconnecting its short-lived observers before returning.
type PerformanceIn struct {
	ObserveMS int `json:"observe_ms,omitempty"`
}

func (in PerformanceIn) validate() error {
	if in.ObserveMS < 0 || in.ObserveMS > MaxPerformanceObserveMS {
		return &Error{
			Status: http.StatusBadRequest,
			Msg:    fmt.Sprintf("observe_ms: must be between 0 and %d", MaxPerformanceObserveMS),
		}
	}
	return nil
}

// readPerformance collects navigation, paint, per-resource network phases,
// responsiveness metrics (LCP, CLS, INP/event timing, long tasks / long
// animation frames), and JS heap inside the isolated world. Every
// PerformanceObserver is local and disconnected in finally before returning;
// no main-world state, marks, measures, or permanent observers are left behind.
const readPerformance = `(async(since,observeMS)=>{
 const p=performance,origin=p.timeOrigin;
 const now=()=>{const v=p.now();return Number.isFinite(v)&&v>=0?v:0};
 const num=v=>(typeof v==="number"&&Number.isFinite(v)?v:0);
 const whole=v=>Math.round(num(v));
 const locOrigin=(typeof location==="object"&&location&&typeof location.origin==="string")?location.origin:"";
 const isCrossOrigin=raw=>{
  if(!raw||!locOrigin||locOrigin==="null")return false;
  try{const u=new URL(raw,locOrigin);return (u.protocol==="http:"||u.protocol==="https:")&&u.origin!==locOrigin}catch{return false}
 };
 const hasPO=typeof PerformanceObserver==="function";
 const supported=hasPO&&Array.isArray(PerformanceObserver.supportedEntryTypes)?PerformanceObserver.supportedEntryTypes:[];
 const can=t=>supported.includes(t);
 const observers=[];
 let lcp=null,lcpCount=0;
 const shifts=[];let shiftsTruncated=false;
 const events=[];let eventsTruncated=false;
 let firstInput=null;
 const longTasks=[];let longTasksTruncated=false;
 const loafs=[];let loafsTruncated=false;
 const capShifts=250,capEvents=250,capLong=200;
 const recordLCP=e=>{
  const start=num(e.startTime);
  if(start<=0||origin+start<=since)return;
  lcpCount++;
  if(!lcp||start>=lcp.start){
   lcp={start,renderTime:num(e.renderTime),loadTime:num(e.loadTime),size:num(e.size),
    url:typeof e.url==="string"&&e.url.length<=4096?e.url:""};
  }
 };
 const recordShift=e=>{
  const start=num(e.startTime),val=num(e.value);
  if(origin+start<=since||val<=0)return;
  if(shifts.length>=capShifts){shiftsTruncated=true;return}
  shifts.push({start,value:val,hadRecentInput:!!e.hadRecentInput});
 };
 const recordEvent=e=>{
  const start=num(e.startTime);
  if(origin+start<=since)return;
  const iid=whole(e.interactionId);
  if(iid<=0)return;
  if(events.length>=capEvents){eventsTruncated=true;return}
  events.push({name:typeof e.name==="string"?e.name.slice(0,32):"",start,
   processingStart:num(e.processingStart),processingEnd:num(e.processingEnd),
   duration:num(e.duration),interactionId:iid});
 };
 const recordFirstInput=e=>{
  const start=num(e.startTime);
  if(origin+start<=since)return;
  firstInput={name:typeof e.name==="string"?e.name.slice(0,32):"",start,
   processingStart:num(e.processingStart),processingEnd:num(e.processingEnd),
   duration:num(e.duration),interactionId:whole(e.interactionId)};
 };
 const recordLongTask=e=>{
  const start=num(e.startTime),dur=num(e.duration);
  if(origin+start<=since||dur<=0)return;
  if(longTasks.length>=capLong){longTasksTruncated=true;return}
  longTasks.push({start,duration:dur});
 };
 const recordLoAF=e=>{
  const start=num(e.startTime),dur=num(e.duration);
  if(origin+start<=since||dur<=0)return;
  if(loafs.length>=capLong){loafsTruncated=true;return}
  loafs.push({start,duration:dur,blockingDuration:num(e.blockingDuration)});
 };
 const attach=(type,opts,fn)=>{
  if(!can(type))return false;
  try{
   const obs=new PerformanceObserver(list=>{for(const e of list.getEntries())fn(e)});
   obs.observe(opts);
   observers.push({obs,fn});
   return true;
  }catch{return false}
 };
 const windowStart=now();
 let lcpSupported=false,clsSupported=false,eventSupported=false,fiSupported=false,ltSupported=false,loafSupported=false;
 try{
  lcpSupported=attach("largest-contentful-paint",{type:"largest-contentful-paint",buffered:true},recordLCP);
  clsSupported=attach("layout-shift",{type:"layout-shift",buffered:true},recordShift);
  eventSupported=attach("event",{type:"event",buffered:true,durationThreshold:16},recordEvent);
  fiSupported=attach("first-input",{type:"first-input",buffered:true},recordFirstInput);
  loafSupported=attach("long-animation-frame",{type:"long-animation-frame",buffered:true},recordLoAF);
  if(observeMS>0){ltSupported=attach("longtask",{type:"longtask"},recordLongTask)}else{ltSupported=can("longtask")}
  const wait=observeMS>0?observeMS:(observers.length>0?50:0);
  if(wait>0){await new Promise(resolve=>setTimeout(resolve,wait))}
  for(const item of observers){try{for(const e of item.obs.takeRecords())item.fn(e)}catch{}}
 }finally{
  for(const item of observers){try{item.obs.disconnect()}catch{}}
 }
 const windowEnd=now();
 const n=p.getEntriesByType("navigation")[0],all=p.getEntriesByType("resource"),entries=all.slice(-250);
 const kinds=["script","link","img","fetch","xmlhttprequest","css","iframe","video","audio"];
 const paintNames=["first-paint","first-contentful-paint"];
 const navBeforeCutoff=!(n&&origin>since);
 const navTiming=n&&origin>since?{
  start:num(n.startTime),fetchStart:num(n.fetchStart),
  domainLookupStart:num(n.domainLookupStart),domainLookupEnd:num(n.domainLookupEnd),
  connectStart:num(n.connectStart),connectEnd:num(n.connectEnd),
  secureConnectionStart:num(n.secureConnectionStart),
  requestStart:num(n.requestStart),responseStart:num(n.responseStart),responseEnd:num(n.responseEnd),
  duration:num(n.duration),transferSize:whole(n.transferSize),
  encodedBodySize:whole(n.encodedBodySize),decodedBodySize:whole(n.decodedBodySize),
  deliveryType:typeof n.deliveryType==="string"?n.deliveryType.slice(0,32):"",
  protocol:typeof n.nextHopProtocol==="string"?n.nextHopProtocol.slice(0,16):"",
  url:typeof n.name==="string"&&n.name.length<=4096?n.name:""
 }:null;
 let mem=null;
 if(p.memory&&typeof p.memory==="object"){
  const used=whole(p.memory.usedJSHeapSize),total=whole(p.memory.totalJSHeapSize),limit=whole(p.memory.jsHeapSizeLimit);
  if(used>0||total>0||limit>0){mem={used,total,limit}}
 }
 const interactionCount=(origin>since&&typeof p.interactionCount==="number"&&Number.isFinite(p.interactionCount)&&p.interactionCount>=0)?whole(p.interactionCount):-1;
 return {
  origin,docOrigin:locOrigin,available:true,limited:all.length>=250,
  nav:n&&origin>since?[num(n.responseStart),num(n.domContentLoadedEventEnd),num(n.loadEventEnd)]:null,
  paints:(p.getEntriesByType("paint")||[]).filter(e=>paintNames.includes(e.name)&&e.startTime>0&&origin+e.startTime>since).map(e=>({name:e.name,start:num(e.startTime)})),
  resources:entries.map((r,i)=>({
   id:i+1,start:num(r.startTime),fetchStart:num(r.fetchStart),
   domainLookupStart:num(r.domainLookupStart),domainLookupEnd:num(r.domainLookupEnd),
   connectStart:num(r.connectStart),connectEnd:num(r.connectEnd),
   secureConnectionStart:num(r.secureConnectionStart),
   requestStart:num(r.requestStart),responseStart:num(r.responseStart),responseEnd:num(r.responseEnd),
   status:whole(r.responseStatus),duration:num(r.duration),
   transferSize:whole(r.transferSize),encodedBodySize:whole(r.encodedBodySize),decodedBodySize:whole(r.decodedBodySize),
   deliveryType:typeof r.deliveryType==="string"?r.deliveryType.slice(0,32):"",
   protocol:typeof r.nextHopProtocol==="string"?r.nextHopProtocol.slice(0,16):"",
   renderBlockingStatus:typeof r.renderBlockingStatus==="string"?r.renderBlockingStatus.slice(0,32):"",
   kind:kinds.includes(r.initiatorType)?r.initiatorType:"other",
   url:typeof r.name==="string"&&r.name.length<=4096?r.name:"",
   cached:r.deliveryType==="cache",
   crossOrigin:isCrossOrigin(typeof r.name==="string"?r.name:"")
  })).filter(r=>origin+r.start>since),
  perf:{
   observeMS:observeMS>0?observeMS:0,
   windowStart,windowEnd,docElapsedMS:windowEnd,cutoffActive:navBeforeCutoff,
   navTiming,lcpSupported,lcp,lcpCount,clsSupported,shifts,shiftsTruncated,
   eventSupported,fiSupported,events,eventsTruncated,firstInput,interactionCount,
   longTaskSupported:ltSupported,longTaskObserved:observeMS>0&&ltSupported,
   longTasks,longTasksTruncated,loafSupported,loafs,loafsTruncated,memory:mem
  }
 };
})`

type lcpEntry struct {
	Start      float64 `json:"start"`
	RenderTime float64 `json:"renderTime"`
	LoadTime   float64 `json:"loadTime"`
	Size       float64 `json:"size"`
	URL        string  `json:"url"`
}

type layoutShiftEntry struct {
	Start          float64 `json:"start"`
	Value          float64 `json:"value"`
	HadRecentInput bool    `json:"hadRecentInput"`
}

type eventTimingEntry struct {
	Name            string  `json:"name"`
	Start           float64 `json:"start"`
	ProcessingStart float64 `json:"processingStart"`
	ProcessingEnd   float64 `json:"processingEnd"`
	Duration        float64 `json:"duration"`
	InteractionID   int64   `json:"interactionId"`
}

type longTaskEntry struct {
	Start            float64 `json:"start"`
	Duration         float64 `json:"duration"`
	BlockingDuration float64 `json:"blockingDuration,omitempty"`
}

type jsHeapMemory struct {
	Used  int64 `json:"used"`
	Total int64 `json:"total"`
	Limit int64 `json:"limit"`
}

type perfMetrics struct {
	ObserveMS          int                `json:"observeMS"`
	WindowStart        float64            `json:"windowStart"`
	WindowEnd          float64            `json:"windowEnd"`
	DocElapsedMS       float64            `json:"docElapsedMS"`
	CutoffActive       bool               `json:"cutoffActive"`
	NavTiming          *resourceTime      `json:"navTiming"`
	LCPSupported       bool               `json:"lcpSupported"`
	LCP                *lcpEntry          `json:"lcp"`
	LCPCount           int                `json:"lcpCount"`
	CLSSupported       bool               `json:"clsSupported"`
	Shifts             []layoutShiftEntry `json:"shifts"`
	ShiftsTruncated    bool               `json:"shiftsTruncated"`
	EventSupported     bool               `json:"eventSupported"`
	FISupported        bool               `json:"fiSupported"`
	Events             []eventTimingEntry `json:"events"`
	EventsTruncated    bool               `json:"eventsTruncated"`
	FirstInput         *eventTimingEntry  `json:"firstInput"`
	InteractionCount   int                `json:"interactionCount"`
	LongTaskSupported  bool               `json:"longTaskSupported"`
	LongTaskObserved   bool               `json:"longTaskObserved"`
	LongTasks          []longTaskEntry    `json:"longTasks"`
	LongTasksTruncated bool               `json:"longTasksTruncated"`
	LoAFSupported      bool               `json:"loafSupported"`
	LoAFs              []longTaskEntry    `json:"loafs"`
	LoAFsTruncated     bool               `json:"loafsTruncated"`
	Memory             *jsHeapMemory      `json:"memory"`
}

// Performance reads navigation and paint milestones, per-resource network
// phases and render-blocking status, responsiveness metrics (LCP, CLS, INP,
// long tasks), and JS heap on API-mode profiles with DevTools enabled.
func (t *Tools) Performance(ctx context.Context, s sessions.Session, who Caller, in PerformanceIn) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	if s.Mode != profiles.ModeAPI {
		return "", &Error{Status: http.StatusConflict, Msg: "DevTools require API mode. Visual mode cannot attach to the page."}
	}
	if !t.devToolsEnabled(ctx, s.Profile) {
		return "", &Error{Status: http.StatusForbidden, Msg: "DevTools are disabled for this profile."}
	}
	timeout := 6*time.Second + time.Duration(in.ObserveMS)*time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return runWith(ctx, t, s, who, toolsAllowList, func(c *call) (string, error) {
		ctx := c.lease.Ctx
		changed := &Error{Status: http.StatusConflict, Msg: "Diagnostic unavailable. The active document or session may have changed."}
		if err := c.refresh(ctx); err != nil {
			return "", changed
		}
		since := s.CreatedAt
		if c.lease.DiagnosticsSince.After(since) {
			since = c.lease.DiagnosticsSince
		}
		var o observation
		expr := fmt.Sprintf("%s(%d,%d)", readPerformance, since.UnixMilli(), in.ObserveMS)
		if err := c.tgt.Eval(ctx, c.world, expr, &o); err != nil || o.Origin <= 0 {
			return "", changed
		}
		vis, err := c.visibility(ctx, c.tgt, t.quick)
		if err != nil || vis != "visible" {
			return "", changed
		}
		f, err := c.topFrame(ctx, c.tgt)
		if err != nil || f.ID != c.frame || f.LoaderID == "" || f.LoaderID != c.loader || !t.devToolsEnabled(ctx, s.Profile) || ctx.Err() != nil {
			return "", changed
		}
		body := "Partial snapshot. Shared profile activity can include other agents."
		if c.lease.Generation > 0 || !c.lease.DiagnosticsSince.IsZero() {
			body += " Human control or reconnection occurred. Older entries filtered. Delayed activity may still appear."
		}
		return fence.Wrap("browser performance", body+"\n"+o.reportWith("performance", c.scrubProfile())), nil
	})
}

type phaseState uint8

const (
	phaseOK phaseState = iota
	phaseNA
	phaseUnavailable
)

type phaseMetric struct {
	State  phaseState
	MS     float64
	Reason string
}

type resourcePhases struct {
	DNS               phaseMetric
	Connect           phaseMetric
	TLS               phaseMetric
	TTFB              phaseMetric
	Transfer          phaseMetric
	TransferBytes     int64
	RenderBlocking    string
	Cached            bool
	CrossOriginMasked bool
	Reused            bool
}

func validTS(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func validNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func normalizeRenderBlocking(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "blocking":
		return "blocking"
	case "non-blocking":
		return "non-blocking"
	default:
		return "unavailable"
	}
}

func parseSchemeAndOrigin(raw string) (scheme, origin string) {
	if raw == "" {
		return "", ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", ""
	}
	s := strings.ToLower(u.Scheme)
	if s != "http" && s != "https" {
		return s, ""
	}
	return s, s + "://" + strings.ToLower(u.Host)
}

// computeResourcePhases calculates non-overlapping DNS, TCP connect, TLS,
// TTFB, and transfer phase durations from a Resource Timing entry, labeling
// connection reuse, cache hits, cross-origin Timing-Allow-Origin masking, and
// missing or inconsistent timestamps explicitly.
func computeResourcePhases(r resourceTime, docOrigin string) resourcePhases {
	out := resourcePhases{
		TransferBytes:  -1,
		RenderBlocking: normalizeRenderBlocking(r.RenderBlockingStatus),
	}
	scheme, urlOrigin := parseSchemeAndOrigin(r.URL)
	isHTTP := scheme == "http"
	isHTTPS := scheme == "https"
	crossOrigin := r.CrossOrigin || (docOrigin != "" && urlOrigin != "" && !strings.EqualFold(docOrigin, urlOrigin))
	cached := r.Cached || strings.EqualFold(r.DeliveryType, "cache") ||
		(r.TransferSize == 0 && r.EncodedBodySize > 0 && validTS(r.ResponseEnd))
	out.Cached = cached

	hasDetailed := validTS(r.DomainLookupStart) || validTS(r.DomainLookupEnd) ||
		validTS(r.ConnectStart) || validTS(r.ConnectEnd) ||
		validTS(r.SecureConnectionStart) || validTS(r.RequestStart) || validTS(r.ResponseStart)

	if !hasDetailed {
		switch {
		case cached:
			na := phaseMetric{State: phaseNA, Reason: "cache"}
			out.DNS, out.Connect, out.TLS, out.TTFB, out.Transfer = na, na, na, na, na
			out.TransferBytes = 0
		case crossOrigin || (r.Status == 0 && r.TransferSize == 0 && r.EncodedBodySize == 0 && r.DecodedBodySize == 0 && validTS(r.ResponseEnd)):
			out.CrossOriginMasked = true
			un := phaseMetric{State: phaseUnavailable, Reason: "cross-origin timing masked"}
			out.DNS, out.Connect, out.TLS, out.TTFB, out.Transfer = un, un, un, un, un
		default:
			un := phaseMetric{State: phaseUnavailable, Reason: "missing"}
			out.DNS, out.Connect, out.TLS, out.TTFB, out.Transfer = un, un, un, un, un
			if r.TransferSize > 0 {
				out.TransferBytes = r.TransferSize
			}
		}
		return out
	}

	if cached {
		na := phaseMetric{State: phaseNA, Reason: "cache"}
		out.DNS, out.Connect, out.TLS = na, na, na
		if validTS(r.RequestStart) && validTS(r.ResponseStart) && r.ResponseStart >= r.RequestStart {
			out.TTFB = phaseMetric{State: phaseOK, MS: r.ResponseStart - r.RequestStart, Reason: "cache"}
		} else {
			out.TTFB = na
		}
		if validTS(r.ResponseStart) && validTS(r.ResponseEnd) && r.ResponseEnd >= r.ResponseStart {
			out.Transfer = phaseMetric{State: phaseOK, MS: r.ResponseEnd - r.ResponseStart, Reason: "cache"}
		} else {
			out.Transfer = na
		}
		out.TransferBytes = 0
		return out
	}

	connPresent := validTS(r.ConnectStart) && validTS(r.ConnectEnd)
	connReused := connPresent && r.ConnectEnd == r.ConnectStart
	out.Reused = connReused

	// DNS phase.
	switch {
	case !validTS(r.DomainLookupStart) || !validTS(r.DomainLookupEnd):
		out.DNS = phaseMetric{State: phaseUnavailable, Reason: "missing"}
	case r.DomainLookupEnd < r.DomainLookupStart:
		out.DNS = phaseMetric{State: phaseUnavailable, Reason: "invalid timestamp order"}
	case r.DomainLookupEnd == r.DomainLookupStart:
		reason := "cached/reused"
		if connReused {
			reason = "reused"
		}
		out.DNS = phaseMetric{State: phaseOK, MS: 0, Reason: reason}
	default:
		out.DNS = phaseMetric{State: phaseOK, MS: r.DomainLookupEnd - r.DomainLookupStart}
	}

	// TCP connect and TLS handshake phases (non-overlapping when TLS occurs:
	// secureConnectionStart sits inside [connectStart, connectEnd]).
	switch {
	case !connPresent:
		out.Connect = phaseMetric{State: phaseUnavailable, Reason: "missing"}
		if isHTTP {
			out.TLS = phaseMetric{State: phaseNA, Reason: "plain HTTP"}
		} else {
			out.TLS = phaseMetric{State: phaseUnavailable, Reason: "missing"}
		}
	case r.ConnectEnd < r.ConnectStart:
		inv := phaseMetric{State: phaseUnavailable, Reason: "invalid timestamp order"}
		out.Connect, out.TLS = inv, inv
	case connReused:
		out.Connect = phaseMetric{State: phaseOK, MS: 0, Reason: "reused"}
		switch {
		case validTS(r.SecureConnectionStart):
			if r.SecureConnectionStart == r.ConnectEnd {
				out.TLS = phaseMetric{State: phaseOK, MS: 0, Reason: "reused"}
			} else {
				out.TLS = phaseMetric{State: phaseUnavailable, Reason: "invalid timestamp order"}
			}
		case isHTTP:
			out.TLS = phaseMetric{State: phaseNA, Reason: "plain HTTP"}
		default:
			out.TLS = phaseMetric{State: phaseOK, MS: 0, Reason: "reused"}
		}
	case validTS(r.SecureConnectionStart):
		if r.SecureConnectionStart < r.ConnectStart || r.SecureConnectionStart > r.ConnectEnd {
			inv := phaseMetric{State: phaseUnavailable, Reason: "invalid timestamp order"}
			out.Connect, out.TLS = inv, inv
		} else {
			out.Connect = phaseMetric{State: phaseOK, MS: r.SecureConnectionStart - r.ConnectStart}
			out.TLS = phaseMetric{State: phaseOK, MS: r.ConnectEnd - r.SecureConnectionStart}
		}
	default:
		out.Connect = phaseMetric{State: phaseOK, MS: r.ConnectEnd - r.ConnectStart}
		switch {
		case isHTTP:
			out.TLS = phaseMetric{State: phaseNA, Reason: "plain HTTP"}
		case isHTTPS:
			out.TLS = phaseMetric{State: phaseUnavailable, Reason: "missing secureConnectionStart"}
		default:
			out.TLS = phaseMetric{State: phaseNA, Reason: "no TLS"}
		}
	}

	// TTFB (requestStart -> responseStart).
	switch {
	case !validTS(r.RequestStart) || !validTS(r.ResponseStart):
		out.TTFB = phaseMetric{State: phaseUnavailable, Reason: "missing"}
	case r.ResponseStart < r.RequestStart:
		out.TTFB = phaseMetric{State: phaseUnavailable, Reason: "invalid timestamp order"}
	default:
		out.TTFB = phaseMetric{State: phaseOK, MS: r.ResponseStart - r.RequestStart}
	}

	// Transfer (responseStart -> responseEnd).
	switch {
	case !validTS(r.ResponseStart) || !validTS(r.ResponseEnd):
		out.Transfer = phaseMetric{State: phaseUnavailable, Reason: "missing"}
	case r.ResponseEnd < r.ResponseStart:
		out.Transfer = phaseMetric{State: phaseUnavailable, Reason: "invalid timestamp order"}
	default:
		out.Transfer = phaseMetric{State: phaseOK, MS: r.ResponseEnd - r.ResponseStart}
	}

	if r.TransferSize > 0 {
		out.TransferBytes = r.TransferSize
	}
	return out
}

func formatPhaseValue(m phaseMetric) string {
	switch m.State {
	case phaseOK:
		if m.Reason != "" {
			return fmt.Sprintf("%.0f ms (%s)", m.MS, m.Reason)
		}
		return fmt.Sprintf("%.0f ms", m.MS)
	case phaseNA:
		if m.Reason != "" {
			return "n/a (" + m.Reason + ")"
		}
		return "n/a"
	default:
		if m.Reason != "" {
			return "unavailable (" + m.Reason + ")"
		}
		return "unavailable"
	}
}

func formatResourcePhasesLine(prefix string, ph resourcePhases, includeBlocking bool) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(": ")
	// Compact form when all five network phases share the same unavailable/NA reason
	// (e.g. cross-origin TAO masking, cache hit without stamps, or missing entry).
	allSame := ph.DNS.State != phaseOK &&
		ph.DNS == ph.Connect && ph.DNS == ph.TLS && ph.DNS == ph.TTFB && ph.DNS == ph.Transfer
	if allSame {
		b.WriteString("dns/connect/tls/ttfb/transfer ")
		b.WriteString(formatPhaseValue(ph.DNS))
	} else {
		b.WriteString("dns ")
		b.WriteString(formatPhaseValue(ph.DNS))
		b.WriteString(", connect ")
		b.WriteString(formatPhaseValue(ph.Connect))
		b.WriteString(", tls ")
		b.WriteString(formatPhaseValue(ph.TLS))
		b.WriteString(", ttfb ")
		b.WriteString(formatPhaseValue(ph.TTFB))
		b.WriteString(", transfer ")
		b.WriteString(formatPhaseValue(ph.Transfer))
		if ph.Transfer.State == phaseOK && ph.TransferBytes >= 0 && !ph.Cached {
			b.WriteString(" (")
			b.WriteString(formatBytesSI(ph.TransferBytes))
			b.WriteByte(')')
		}
	}
	if includeBlocking {
		b.WriteString(", render-blocking: ")
		b.WriteString(ph.RenderBlocking)
	}
	return b.String()
}

type clsWindow struct {
	Start float64
	End   float64
	Score float64
	Count int
}

type clsSummary struct {
	Score         float64
	WindowCount   int
	ShiftCount    int
	IgnoredRecent int
	WorstWindow   *clsWindow
}

// computeCLS groups unexpected layout shifts (hadRecentInput == false) into
// Web Vitals session windows (at most 1 s gap between consecutive shifts and
// at most 5 s total window span) and returns the maximum window score.
func computeCLS(entries []layoutShiftEntry) clsSummary {
	var out clsSummary
	unexpected := make([]layoutShiftEntry, 0, len(entries))
	for _, e := range entries {
		if !validNonNeg(e.Start) || !validTS(e.Value) {
			continue
		}
		if e.HadRecentInput {
			out.IgnoredRecent++
			continue
		}
		unexpected = append(unexpected, e)
	}
	if len(unexpected) == 0 {
		return out
	}
	slices.SortStableFunc(unexpected, func(a, b layoutShiftEntry) int {
		return cmp.Compare(a.Start, b.Start)
	})
	var windows []clsWindow
	for _, e := range unexpected {
		if len(windows) == 0 {
			windows = append(windows, clsWindow{Start: e.Start, End: e.Start, Score: e.Value, Count: 1})
			continue
		}
		cur := &windows[len(windows)-1]
		if e.Start-cur.End > clsGapMS || e.Start-cur.Start > clsWindowMS {
			windows = append(windows, clsWindow{Start: e.Start, End: e.Start, Score: e.Value, Count: 1})
		} else {
			cur.End = e.Start
			cur.Score += e.Value
			cur.Count++
		}
	}
	out.ShiftCount = len(unexpected)
	out.WindowCount = len(windows)
	best := windows[0]
	for _, w := range windows[1:] {
		if w.Score > best.Score {
			best = w
		}
	}
	out.Score = best.Score
	out.WorstWindow = &best
	return out
}

type groupedInteraction struct {
	InteractionID     int64
	Name              string
	Start             float64
	Duration          float64
	InputDelay        float64
	ProcessingTime    float64
	PresentationDelay float64
	HasBreakdown      bool
	EventCount        int
}

type inpSummary struct {
	INPMS             float64
	Selected          *groupedInteraction
	Worst             *groupedInteraction
	ObservedCount     int
	TotalInteractions int
	UsedFirstInput    bool
	Partial           bool
	PartialReason     string
}

func sanitizeEventName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if b.Len() >= 24 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	if b.Len() == 0 {
		return "event"
	}
	return b.String()
}

func applyEventBreakdown(g *groupedInteraction, e eventTimingEntry) {
	g.Duration = e.Duration
	g.Name = sanitizeEventName(e.Name)
	g.HasBreakdown = false
	if validNonNeg(e.ProcessingStart) && validNonNeg(e.ProcessingEnd) &&
		e.ProcessingStart >= e.Start && e.ProcessingEnd >= e.ProcessingStart && e.ProcessingStart > 0 {
		g.InputDelay = e.ProcessingStart - e.Start
		g.ProcessingTime = e.ProcessingEnd - e.ProcessingStart
		end := e.Start + e.Duration
		if end >= e.ProcessingEnd {
			g.PresentationDelay = end - e.ProcessingEnd
		} else {
			g.PresentationDelay = 0
		}
		g.HasBreakdown = true
	}
}

// computeINP groups Event Timing entries by interactionId (> 0), takes the
// maximum duration within each interaction, optionally merges first-input,
// and selects the Web Vitals INP interaction (worst for < 50 interactions,
// 98th percentile for >= 50).
func computeINP(events []eventTimingEntry, firstInput *eventTimingEntry, interactionCount int, truncated, cutoffActive bool) inpSummary {
	var out inpSummary
	byID := map[int64]*groupedInteraction{}
	for _, e := range events {
		if e.InteractionID <= 0 || !validNonNeg(e.Start) || !validNonNeg(e.Duration) {
			continue
		}
		g, ok := byID[e.InteractionID]
		if !ok {
			g = &groupedInteraction{
				InteractionID: e.InteractionID,
				Start:         e.Start,
				EventCount:    1,
			}
			applyEventBreakdown(g, e)
			byID[e.InteractionID] = g
			continue
		}
		g.EventCount++
		if e.Start < g.Start {
			g.Start = e.Start
		}
		if e.Duration > g.Duration {
			applyEventBreakdown(g, e)
		}
	}
	if firstInput != nil && validNonNeg(firstInput.Start) && validNonNeg(firstInput.Duration) {
		if firstInput.InteractionID > 0 {
			g, ok := byID[firstInput.InteractionID]
			if !ok {
				g = &groupedInteraction{
					InteractionID: firstInput.InteractionID,
					Start:         firstInput.Start,
					EventCount:    1,
				}
				applyEventBreakdown(g, *firstInput)
				byID[firstInput.InteractionID] = g
				out.UsedFirstInput = true
			} else if firstInput.Duration > g.Duration {
				applyEventBreakdown(g, *firstInput)
			}
		} else if len(byID) == 0 && firstInput.Duration > 0 {
			g := &groupedInteraction{Start: firstInput.Start, EventCount: 1}
			applyEventBreakdown(g, *firstInput)
			byID[0] = g
			out.UsedFirstInput = true
		}
	}

	list := make([]groupedInteraction, 0, len(byID))
	for _, g := range byID {
		list = append(list, *g)
	}
	slices.SortStableFunc(list, func(a, b groupedInteraction) int {
		if c := cmp.Compare(b.Duration, a.Duration); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.InteractionID, b.InteractionID)
	})

	out.ObservedCount = len(list)
	total := len(list)
	if interactionCount > total {
		total = interactionCount
	}
	out.TotalInteractions = total

	if len(list) > 0 {
		idx := min(len(list)-1, total/50)
		sel := list[idx]
		worst := list[0]
		out.Selected = &sel
		out.Worst = &worst
		out.INPMS = sel.Duration
	}

	switch {
	case cutoffActive:
		out.Partial = true
		out.PartialReason = "filtered after cutoff"
	case truncated:
		out.Partial = true
		out.PartialReason = "event buffer capped"
	case interactionCount > len(list) && len(list) > 0:
		out.Partial = true
		out.PartialReason = fmt.Sprintf("%d of %d interactions met buffered threshold", len(list), interactionCount)
	}
	return out
}

type longTaskSummary struct {
	Source          string
	Count           int
	MaxMS           float64
	TotalDurationMS float64
	TotalBlockingMS float64
	Partial         bool
	Unavailable     bool
	UnavailableNote string
}

func aggregateLongTasks(entries []longTaskEntry, source string, partial, animationFrames bool) longTaskSummary {
	out := longTaskSummary{Source: source, Partial: partial}
	for _, e := range entries {
		if !validNonNeg(e.Start) || !validTS(e.Duration) {
			continue
		}
		out.Count++
		out.TotalDurationMS += e.Duration
		if e.Duration > out.MaxMS {
			out.MaxMS = e.Duration
		}
		blocking := e.BlockingDuration
		if !animationFrames {
			blocking = max(0, e.Duration-50)
		} else if !validNonNeg(blocking) {
			continue // A frame may contain several short tasks. Never infer blocking from its length.
		}
		out.TotalBlockingMS += blocking
	}
	return out
}

func computeLongTasks(p *perfMetrics) longTaskSummary {
	if p == nil {
		return longTaskSummary{
			Unavailable:     true,
			UnavailableNote: "unavailable (longtask is not buffered; pass observe_ms > 0)",
		}
	}
	if p.LongTaskObserved && len(p.LongTasks) > 0 {
		return aggregateLongTasks(p.LongTasks, "longtask, live window", true, false)
	}
	if p.LoAFSupported && (len(p.LoAFs) > 0 || !p.LongTaskObserved) {
		partial := p.CutoffActive || p.LoAFsTruncated
		return aggregateLongTasks(p.LoAFs, "long-animation-frame, buffered", partial, true)
	}
	if p.LongTaskObserved {
		return aggregateLongTasks(p.LongTasks, "longtask, live window", true, false)
	}
	return longTaskSummary{
		Unavailable:     true,
		UnavailableNote: "unavailable (longtask is not buffered; pass observe_ms > 0)",
	}
}

func formatBytesSI(n int64) string {
	if n < 0 {
		return "unavailable"
	}
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 1_000_000:
		return fmt.Sprintf("%.1f kB", float64(n)/1000.0)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/1_000_000.0)
	}
}

func (o observation) appendPerformance(b *strings.Builder, scrub func(string) string) {
	if p := o.Perf; p != nil {
		if p.ObserveMS > 0 {
			fmt.Fprintf(b, "Observation window: buffered document history + %d ms live window (%.0f..%.0f ms since navigation start).", p.ObserveMS, cleanMS(p.WindowStart), cleanMS(p.WindowEnd))
		} else {
			fmt.Fprintf(b, "Observation window: buffered document history (0..%.0f ms since navigation start; no live wait).", cleanMS(p.DocElapsedMS))
		}
		if p.CutoffActive {
			b.WriteString(" Partial: entries before cutoff filtered.")
		}
		b.WriteString(" Units: ms, bytes (B/kB/MB), CLS unitless.\n")
		b.WriteString("Limitations: phases exclude redirects/queueing; buffered event timing omits fast interactions under 104 ms; JS heap is quantized; observers disconnected before reply.\n")
	} else {
		b.WriteString("Observation window: buffered document history (no live wait). Units: ms, bytes (B/kB/MB), CLS unitless.\n")
	}

	if len(o.Nav) != 3 {
		fmt.Fprintln(b, "Navigation unavailable or before cutoff.")
	} else {
		fmt.Fprintln(b, "From document navigation start (not a client-side route change):")
		for i, label := range []string{"response start", "DOMContentLoaded", "load"} {
			if o.Nav[i] <= 0 {
				fmt.Fprintf(b, "%s pending or unavailable\n", label)
			} else {
				fmt.Fprintf(b, "%s %.0f ms\n", label, o.Nav[i])
			}
		}
		if o.Perf != nil && o.Perf.NavTiming != nil {
			nph := computeResourcePhases(*o.Perf.NavTiming, o.DocOrigin)
			fmt.Fprintln(b, formatResourcePhasesLine("navigation phases", nph, false))
		}
	}

	paints := o.paintMilestones()
	if len(paints) == 0 {
		fmt.Fprintln(b, "Paint milestones unavailable or before cutoff.")
	} else {
		for _, p := range paints {
			fmt.Fprintf(b, "%s %.0f ms\n", p.Name, cleanMS(p.Start))
		}
	}

	o.appendResponsiveness(b, scrub)

	// Count render-blocking status across all retained resources.
	blocking, nonBlocking, unknownBlocking := 0, 0, 0
	for _, r := range o.Resources {
		switch normalizeRenderBlocking(r.RenderBlockingStatus) {
		case "blocking":
			blocking++
		case "non-blocking":
			nonBlocking++
		default:
			unknownBlocking++
		}
	}
	if len(o.Resources) > 0 {
		fmt.Fprintf(b, "Render-blocking resources: %d blocking, %d non-blocking, %d unavailable\n", blocking, nonBlocking, unknownBlocking)
	}

	fmt.Fprintln(b, "Slowest resources. Durations may overlap. Cache shown only when reported.")
	rows := slices.Clone(o.Resources)
	slices.SortStableFunc(rows, func(a, b resourceTime) int {
		da, db := cleanMS(a.Duration), cleanMS(b.Duration)
		if da > db {
			return -1
		}
		if da < db {
			return 1
		}
		return 0
	})
	top := rows[:min(5, len(rows))]
	for i, r := range top {
		id := r.ID
		if id <= 0 {
			id = i + 1
		}
		fmt.Fprintf(b, "#%d %s %.0f ms, start +%.0f ms, %s", id, resourceKind(r.Kind), cleanMS(r.Duration), cleanMS(r.Start), resourceOutcome(r.Status))
		if r.Cached {
			b.WriteString(" (cache)")
		}
		if u := formatURL(r.URL, scrub); u != "" {
			b.WriteByte(' ')
			b.WriteString(u)
		}
		b.WriteByte('\n')
	}

	if len(rows) == 0 {
		if b.Len()+len("Resource phases: none (no completed resources)\n") <= maxDiagnosticBytes {
			b.WriteString("Resource phases: none (no completed resources)\n")
		}
		return
	}

	// Build phase lines for the top slowest resources plus up to
	// maxExtraBlockingPhases additional render-blocking resources.
	type numberedRow struct {
		id int
		r  resourceTime
	}
	phaseRows := make([]numberedRow, 0, len(top)+maxExtraBlockingPhases)
	for i, r := range top {
		id := r.ID
		if id <= 0 {
			id = i + 1
		}
		phaseRows = append(phaseRows, numberedRow{id: id, r: r})
	}
	extraBlocking := 0
	for i := len(top); i < len(rows) && extraBlocking < maxExtraBlockingPhases; i++ {
		r := rows[i]
		if normalizeRenderBlocking(r.RenderBlockingStatus) == "blocking" {
			id := r.ID
			if id <= 0 {
				id = i + 1
			}
			phaseRows = append(phaseRows, numberedRow{id: id, r: r})
			extraBlocking++
		}
	}
	phaseLines := make([]string, 0, len(phaseRows))
	for _, nr := range phaseRows {
		ph := computeResourcePhases(nr.r, o.DocOrigin)
		prefix := fmt.Sprintf("r%d %s", nr.id, resourceKind(nr.r.Kind))
		phaseLines = append(phaseLines, formatResourcePhasesLine(prefix, ph, true))
	}
	priorOmitted := max(0, len(rows)-len(phaseRows))
	appendBoundedSection(b, "Resource phases (dns, connect, tls, ttfb, transfer, render-blocking):\n", phaseLines, priorOmitted, "resources", maxDiagnosticBytes)
}

func (o observation) appendResponsiveness(b *strings.Builder, scrub func(string) string) {
	p := o.Perf
	if p == nil {
		b.WriteString("Responsiveness and heap: unavailable (not collected).\n")
		return
	}
	b.WriteString("Responsiveness and heap:\n")

	// LCP
	switch {
	case !p.LCPSupported:
		b.WriteString("LCP: unavailable (largest-contentful-paint unsupported)\n")
	case p.LCP == nil || !validTS(p.LCP.Start):
		if p.CutoffActive {
			b.WriteString("LCP: unavailable (none observed after cutoff)\n")
		} else {
			b.WriteString("LCP: unavailable (no candidate painted yet)\n")
		}
	default:
		note := "partial until first input or unload"
		if p.CutoffActive {
			note = "partial, filtered after cutoff"
		}
		fmt.Fprintf(b, "LCP: %.0f ms (%s", cleanMS(p.LCP.Start), note)
		if p.LCP.Size > 0 {
			fmt.Fprintf(b, ", %.0f px^2", p.LCP.Size)
		}
		if u := formatURL(p.LCP.URL, scrub); u != "" {
			b.WriteString(", ")
			b.WriteString(u)
		}
		b.WriteString(")\n")
	}

	// CLS
	if !p.CLSSupported {
		b.WriteString("CLS: unavailable (layout-shift unsupported)\n")
	} else {
		cls := computeCLS(p.Shifts)
		fmt.Fprintf(b, "CLS: %.3f (%d shifts in %d windows", cls.Score, cls.ShiftCount, cls.WindowCount)
		if cls.IgnoredRecent > 0 {
			fmt.Fprintf(b, ", %d recent-input ignored", cls.IgnoredRecent)
		}
		if p.CutoffActive {
			b.WriteString(", partial: filtered after cutoff")
		} else if p.ShiftsTruncated {
			b.WriteString(", partial: shift buffer capped")
		}
		b.WriteString(")\n")
	}

	// Interaction latency / INP
	if !p.EventSupported && !p.FISupported {
		b.WriteString("INP: unavailable (event timing unsupported)\n")
	} else {
		inp := computeINP(p.Events, p.FirstInput, p.InteractionCount, p.EventsTruncated, p.CutoffActive)
		switch {
		case inp.Selected == nil && p.InteractionCount > 0:
			fmt.Fprintf(b, "INP: unavailable (%d interactions recorded, none met 104 ms buffered threshold; pass observe_ms > 0)\n", p.InteractionCount)
		case inp.Selected == nil:
			if p.CutoffActive {
				b.WriteString("INP: none (no interactions observed after cutoff)\n")
			} else {
				b.WriteString("INP: none (no interactions observed)\n")
			}
		default:
			sel := inp.Selected
			fmt.Fprintf(b, "INP: %.0f ms (%d observed", sel.Duration, inp.ObservedCount)
			if inp.TotalInteractions > inp.ObservedCount {
				fmt.Fprintf(b, " of %d interactions", inp.TotalInteractions)
			}
			if inp.Partial && inp.PartialReason != "" {
				b.WriteString(", partial: ")
				b.WriteString(inp.PartialReason)
			} else if p.ObserveMS == 0 {
				b.WriteString(", partial: buffered omits <104 ms")
			}
			fmt.Fprintf(b, "; %s %.0f ms", sel.Name, sel.Duration)
			if sel.HasBreakdown {
				fmt.Fprintf(b, " [input %.0f, processing %.0f, presentation %.0f ms]", sel.InputDelay, sel.ProcessingTime, sel.PresentationDelay)
			}
			if inp.Worst != nil && inp.Worst.Duration > sel.Duration {
				fmt.Fprintf(b, ", worst %.0f ms", inp.Worst.Duration)
			}
			b.WriteString(")\n")
		}
	}

	// Long tasks / long animation frames
	lt := computeLongTasks(p)
	if lt.Unavailable {
		fmt.Fprintf(b, "long tasks: %s\n", lt.UnavailableNote)
	} else {
		fmt.Fprintf(b, "long tasks (%s): %d", lt.Source, lt.Count)
		if lt.Count > 0 {
			fmt.Fprintf(b, " (max %.0f ms, blocking %.0f ms", lt.MaxMS, lt.TotalBlockingMS)
			if lt.Partial {
				b.WriteString(", partial")
			}
			if !p.LongTaskObserved {
				b.WriteString("; live longtask requires observe_ms")
			}
			b.WriteByte(')')
		} else if !p.LongTaskObserved {
			b.WriteString(" (live longtask requires observe_ms)")
		}
		b.WriteByte('\n')
	}

	// JS heap
	if p.Memory == nil || (p.Memory.Used <= 0 && p.Memory.Total <= 0 && p.Memory.Limit <= 0) {
		b.WriteString("JS heap: unavailable (performance.memory not exposed)\n")
	} else {
		fmt.Fprintf(b, "JS heap: %s used / %s total / %s limit (quantized snapshot)\n",
			formatBytesSI(p.Memory.Used), formatBytesSI(p.Memory.Total), formatBytesSI(p.Memory.Limit))
	}
}
