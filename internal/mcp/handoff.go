package mcp

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// inCallWait is how long a tool call waits for a person before answering
// "still pending": long calls get cut by clients and reverse proxies, so
// the agent waits on in turns with wait_for_handoff.
const inCallWait = 4 * time.Minute

func (s *Server) addHandoffTools(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{Name: "request_handoff", Description: "Ask a person to take over the browser: for a login, 2FA, a CAPTCHA, a payment, a file upload or a check. " +
		"They get a one-time link; you're paused until they hand back. Clients that can open links show it to the user and wait; " +
		"otherwise send the link yourself and call wait_for_handoff. " +
		"If you know where the task ends (the account page after a sign-in), give until_url: the handoff then also ends by itself, as done, " +
		"once the tab in front navigates to an address with that text in its origin and path, after the person opened the link, so you don't wait for a person who forgot to tap Done."}, s.requestHandoff)
	sdk.AddTool(srv, &sdk.Tool{Name: "wait_for_handoff", Description: "Wait for the person to hand back. Returns at once if they have; call it again while it says pending."}, s.waitForHandoff)
	sdk.AddTool(srv, &sdk.Tool{Name: "cancel_handoff", Description: "Withdraw a handoff nobody will take: the link stops working and you get the browser back."}, s.cancelHandoff)
	sdk.AddTool(srv, &sdk.Tool{Name: "fill_credential", Description: "Ask for the profile's login from the admin's vault to be filled into the field that has the focus: its username, password or 2FA code. " +
		"Only for tokens the admin allowed to request logins; list_profiles shows which fields a profile's login has. Click into the field first. " +
		"BrowserPier checks the page (the site must be the login's, the field of the kind asked), then asks a person to approve, as a handoff: " +
		"they allow it once, allow it always for this page, say no, or do it themselves; you're paused meanwhile and get the result as wait_for_handoff's: filled, refused, fill_failed, or done/cant if they did it. " +
		"Once they chose Always, the same request on the same page fills at once, without asking (unless you give require), and the answer says so. " +
		"You never see the value, and it is hidden from everything BrowserPier returns. At most 10 requests per profile in 10 minutes, refused ones included."}, s.fillCredential)
}

type handoffArgs struct {
	SessionID string `json:"session_id" jsonschema:"from start_browser"`
	Reason    string `json:"reason" jsonschema:"sensitive_input (login, 2FA, payment), captcha, file_upload, review or manual_step"`
	Detail    string `json:"detail" jsonschema:"what the person should do, in one sentence: Enter the 2FA code Google sent to your phone"`
	Require   string `json:"require,omitempty" jsonschema:"ask for a stricter check than the profile's: pin or signin"`
	UntilURL  string `json:"until_url,omitempty" jsonschema:"optional: end the handoff by itself when the tab in front navigates to an address whose origin and path contain this text, such as example.com/account or /dashboard; never the query or fragment, so no ? or #; 4 to 200 characters, naming a page: a path with at least 2 characters besides / and . (/account, /ok/), or a host such as example.com, localhost or [::1]:8080 (not .com or www.). A page already there when the person opens the link doesn't count"`
}

type handoffOut struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	URL       string    `json:"url"`
	Origin    string    `json:"origin"`
	ExpiresAt time.Time `json:"expires_at"`
	Note      string    `json:"note"`
	Message   string    `json:"message"`
	Reached   bool      `json:"until_url_reached"`
	Notified  bool      `json:"notified"`
}

// requestHandoff opens a handoff. A client that can open URLs for its user
// (URL elicitation) is asked to show the link, and the call waits for the
// hand-back; any other, or one that doesn't show it, gives the agent the
// link to pass on itself.
func (s *Server) requestHandoff(ctx context.Context, req *sdk.CallToolRequest, in handoffArgs) (*sdk.CallToolResult, any, error) {
	var h handoffOut
	body := map[string]string{"reason": in.Reason, "detail": in.Detail, "require": in.Require, "until_url": in.UntilURL}
	if err := s.callJSON(ctx, req.Extra, "POST", "/api/sessions/"+url.PathEscape(in.SessionID)+"/handoff", body, &h); err != nil {
		return nil, nil, err
	}
	fallback := func(why string) (*sdk.CallToolResult, any, error) {
		also := ""
		if h.Notified {
			// Queued, not delivered: the agent still passes the link on,
			// but a headless one knows to wait rather than cancel.
			also = "The admin was also notified by webhook, so wait for them even if you can't reach anyone. "
		}
		return text("%sSend this link to the person through your own channel: %s\n"+
			"%sIt works once, for 15 minutes. Then call wait_for_handoff with handoff_id %s; you're paused until they hand back. "+
			"If nobody will take it, call cancel_handoff.", why, h.URL, also, h.ID), nil, nil
	}
	msg := "Your agent needs you in its browser"
	if in.Detail != "" {
		msg += ": " + in.Detail
	}
	if h.Origin != "" {
		msg += " (" + h.Origin + ")"
	}
	return s.showLink(ctx, req, h, msg, fallback)
}

// showLink asks a client that can open URLs for its user (URL
// elicitation) to show the handoff's link with msg, and waits for the
// hand-back; any other, or one that doesn't show it, gets fallback's
// answer: the link, for the agent to pass on itself.
func (s *Server) showLink(ctx context.Context, req *sdk.CallToolRequest, h handoffOut, msg string, fallback func(why string) (*sdk.CallToolResult, any, error)) (*sdk.CallToolResult, any, error) {
	caps := req.ClientCapabilities()
	if caps == nil || caps.Elicitation == nil || caps.Elicitation.URL == nil || req.Session == nil {
		return fallback("")
	}
	ectx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	res, err := req.Session.Elicit(ectx, &sdk.ElicitParams{Mode: "url", URL: h.URL, ElicitationID: h.ID,
		Message: msg + ". The link works once, for 15 minutes."})
	cancel()
	switch {
	case err != nil:
		// The handoff is open whatever the client did: never leave the
		// agent without its ID, or the browser waits 15 minutes for nobody.
		return fallback("Your app couldn't show the link. ")
	case res.Action != "accept":
		// Headless clients decline without asking anyone.
		return fallback("The link wasn't opened in your app (" + res.Action + "). If the person is elsewhere: ")
	}
	return s.waitAndReport(ctx, req, h.ID, inCallWait)
}

type credentialArgs struct {
	SessionID string `json:"session_id" jsonschema:"from start_browser"`
	Field     string `json:"field" jsonschema:"username, password or totp (the 2FA code)"`
	Require   string `json:"require,omitempty" jsonschema:"ask for a stricter check than the profile's: signin"`
}

// fillCredential asks for a field of the login to be filled. Under a
// standing approval it is filled at once, and the call says how it went.
// Otherwise the person is asked in BrowserPier's own words (the API's
// prompt), never the agent's: the approval page and the client's prompt
// say the same.
func (s *Server) fillCredential(ctx context.Context, req *sdk.CallToolRequest, in credentialArgs) (*sdk.CallToolResult, any, error) {
	var out struct {
		Handoff handoffOut `json:"handoff"`
		Prompt  string     `json:"prompt"`
		// A standing approval's fill (no handoff): its status and message.
		Standing bool   `json:"standing"`
		Status   string `json:"status"`
		Message  string `json:"message"`
	}
	body := map[string]string{"field": in.Field, "require": in.Require}
	if err := s.callJSON(ctx, req.Extra, "POST", "/api/sessions/"+url.PathEscape(in.SessionID)+"/credential", body, &out); err != nil {
		return nil, nil, err
	}
	if out.Standing {
		return text("%s: %s", out.Status, out.Message), nil, nil
	}
	h := out.Handoff
	fallback := func(why string) (*sdk.CallToolResult, any, error) {
		return text("%sA person must approve this fill. Send them this link through your own channel: %s\n"+
			"It works once, for 15 minutes. Then call wait_for_handoff with handoff_id %s; you're paused until they answer. "+
			"If nobody will, call cancel_handoff.", why, h.URL, h.ID), nil, nil
	}
	return s.showLink(ctx, req, h, out.Prompt, fallback)
}

type handoffIDArgs struct {
	HandoffID string `json:"handoff_id" jsonschema:"from request_handoff"`
}

func (s *Server) cancelHandoff(ctx context.Context, req *sdk.CallToolRequest, in handoffIDArgs) (*sdk.CallToolResult, any, error) {
	var h handoffOut
	if err := s.callJSON(ctx, req.Extra, "DELETE", "/api/handoffs/"+url.PathEscape(in.HandoffID), nil, &h); err != nil {
		return nil, nil, err
	}
	if h.Status != "cancelled" {
		return text("It had already ended: %s. %s", h.Status, h.Message), nil, nil
	}
	return text("Withdrawn. %s", h.Message), nil, nil
}

type waitHandoffArgs struct {
	HandoffID string `json:"handoff_id" jsonschema:"from request_handoff"`
	Seconds   int    `json:"seconds,omitempty" jsonschema:"how long to wait at most, up to 240; default 240"`
}

func (s *Server) waitForHandoff(ctx context.Context, req *sdk.CallToolRequest, in waitHandoffArgs) (*sdk.CallToolResult, any, error) {
	wait := inCallWait
	if in.Seconds > 0 {
		wait = min(time.Duration(in.Seconds)*time.Second, inCallWait)
	}
	return s.waitAndReport(ctx, req, in.HandoffID, wait)
}

// waitAndReport long-polls the handoff, in short turns so it can send
// progress (which keeps some clients from timing out), and says how it
// ended or that it's still open.
func (s *Server) waitAndReport(ctx context.Context, req *sdk.CallToolRequest, id string, wait time.Duration) (*sdk.CallToolResult, any, error) {
	deadline := time.Now().Add(wait)
	token := req.Params.GetProgressToken()
	for turn := 1; ; turn++ {
		left := time.Until(deadline)
		step := min(left, 20*time.Second)
		var h handoffOut
		secs := 0
		if step > 0 {
			secs = int((step + time.Second - 1) / time.Second) // up: a zero wait would spin
		}
		path := "/api/handoffs/" + url.PathEscape(id) + "?wait=" + strconv.Itoa(secs)
		if err := s.callJSON(ctx, req.Extra, "GET", path, nil, &h); err != nil {
			return nil, nil, err
		}
		if h.Status != "pending" {
			if req.Session != nil {
				_ = req.Session.NotifyElicitationComplete(ctx, &sdk.ElicitationCompleteParams{ElicitationID: id})
			}
			return text("%s", handoffEnded(h)), nil, nil
		}
		if time.Until(deadline) <= 0 || ctx.Err() != nil {
			return text("Still waiting for the person (handoff_id %s, the link expires at %s). Call wait_for_handoff again.",
				id, h.ExpiresAt.UTC().Format(time.RFC3339)), nil, nil
		}
		if token != nil && req.Session != nil {
			_ = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{ProgressToken: token,
				Progress: float64(turn), Message: "Waiting for the person to hand back"})
		}
	}
}

// handoffEnded is what wait_for_handoff says of a handoff that is over:
// its status and message, then the person's note, which only a person's
// answer (done or can't) has. Any other note is BrowserPier's (a fill's,
// a reached until_url's) or the agent's own, and the message says it
// already if it says anything.
func handoffEnded(h handoffOut) string {
	out := fmt.Sprintf("Handoff %s: %s", h.Status, h.Message)
	if !strings.HasSuffix(out, ".") {
		out += "."
	}
	if h.Note != "" && !h.Reached && (h.Status == "done" || h.Status == "cant") {
		out += " The person's note: " + h.Note
	}
	return out
}
