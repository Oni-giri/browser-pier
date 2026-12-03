// Package capture captures a browser session's sound for an agent as
// standalone mono Opus-in-Ogg segments under <data dir>/captures/<profile>/<session>/<capture>/,
// separate from profiles/, files/ and recordings/.
//
// Capturing runs only while Gate.Decide allows it: the profile's sound-capture
// switch is on, the session is Running, no handoff is open, no person has
// control, and nothing holds PauseRecording or HoldSession.
//
// The audio stream comes from a browser container a page may have compromised:
// the package checks Ogg page framing and Opus header framing without decoding
// audio, and enforces strict size and rate caps.
package capture

// Reason says why a stretch of a capture has no audio.
type Reason string

const (
	// Person: a person had control in the live view.
	Person Reason = "person"
	// Handoff: a handoff was open (Needs help).
	Handoff Reason = "handoff"
	// Paused: BrowserPier paused capture (PauseRecording).
	Paused Reason = "paused"
	// Held: BrowserPier held the session (HoldSession).
	Held Reason = "held"
	// Off: the profile's sound-capture switch was off or the session was not running.
	Off Reason = "off"
	// Lost: the stream broke, failed framing checks, or exceeded a cap.
	Lost Reason = "lost"
)

// Gate holds every input that decides whether a session's sound may be
// captured right now. It is distinct from recording.Gate because agent
// captures do not read the admin's Record sessions switch and do not close
// after an agent's inactivity tail.
type Gate struct {
	// Enabled is the profile's "Agents may capture sound" switch.
	Enabled bool
	// Running is true only when the session state is Running.
	Running bool
	// NeedsHelp is true while a handoff is open.
	NeedsHelp bool
	// Human is true while a person has control in the live view.
	Human bool
	// Paused is true while PauseRecording is held.
	Paused bool
	// Held is true while HoldSession is held.
	Held bool
}

// Decide reports whether sound may be captured now, and if not, the reason.
func (g Gate) Decide() (bool, Reason) {
	switch {
	case !g.Enabled:
		return false, Off
	case g.NeedsHelp:
		return false, Handoff
	case g.Human:
		return false, Person
	case g.Held:
		return false, Held
	case g.Paused:
		return false, Paused
	case !g.Running:
		return false, Off
	}
	return true, ""
}
