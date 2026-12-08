package fence

import (
	"regexp"
	"slices"
	"strings"
)

// CredentialKind is the kind of value a vault fill types: a login's
// username, its password or a TOTP code.
type CredentialKind string

const (
	CredentialUsername CredentialKind = "username"
	CredentialPassword CredentialKind = "password"
	CredentialTOTP     CredentialKind = "totp"
)

// CredentialField is what BrowserPier read of the focused element a vault
// fill would type into (internal/fillcheck), never its value. Every
// string comes from the page.
type CredentialField struct {
	Tag, Type, Name, ID, Autocomplete string
	// Label is the text of the field's <label>s or its aria-label.
	Label, Placeholder string
	// MaxLength is the field's maxlength, -1 or 0 when it has none.
	MaxLength int
	Disabled  bool
	ReadOnly  bool
	// Rendered: the field has a box of non-zero width and height.
	Rendered bool
	// InIframe: the keyboard's focus is inside a frame of the page, and
	// InClosedShadow: on a custom element whose closed shadow root holds
	// what has it. Neither can be read, so neither can be filled.
	InIframe       bool
	InClosedShadow bool
}

// ClassifyCredentialField says which kind of value the field takes, ""
// for none: the one place a vault fill decides whether a field is a
// username, a password or a TOTP box. A field that matches several is
// judged in the order TOTP (it may be a password input), password, then
// username, which a secret field never is.
//
// Every kind needs an enabled, writable, rendered <input> in the page's
// own document: not in a frame, not behind a closed shadow root.
//
//   - password: type=password, unless autocomplete says new-password or
//     one-time-code, its name, ID, label or placeholder names a one-time
//     or 2FA code, or its maxlength is 1: a split code box is no
//     password field, even one TOTP refuses.
//   - totp: a text, tel, number or password input whose autocomplete says
//     one-time-code or whose name, ID, label or placeholder names a
//     one-time or 2FA code, and whose maxlength, if any, is at least 6:
//     split boxes of one digit each are refused.
//   - username: a text, email or tel input whose autocomplete says
//     username or email, or whose name, ID, label or placeholder names a
//     user, login, email, account or identifier; never a secret field
//     (Secret).
func ClassifyCredentialField(f CredentialField) CredentialKind {
	if !fillable(f) {
		return ""
	}
	typ := strings.ToLower(f.Type)
	auto := strings.Fields(strings.ToLower(f.Autocomplete))
	names := words(f.Name + " " + f.ID + " " + f.Label + " " + f.Placeholder)
	switch {
	case isTOTP(typ, auto, names, f.MaxLength):
		return CredentialTOTP
	case typ == "password" && !slices.Contains(auto, "new-password") && !slices.Contains(auto, "one-time-code") &&
		!totpName.MatchString(names) && f.MaxLength != 1:
		return CredentialPassword
	case isUsername(typ, auto, names) && !Secret(f.Type, f.Autocomplete, f.Name+" "+f.ID+" "+f.Label+" "+f.Placeholder):
		return CredentialUsername
	}
	return ""
}

// fillable is what every kind needs.
func fillable(f CredentialField) bool {
	return strings.EqualFold(f.Tag, "input") && !f.Disabled && !f.ReadOnly && f.Rendered && !f.InIframe && !f.InClosedShadow
}

// totpName names a one-time or 2FA code, in words() form.
var totpName = regexp.MustCompile(` (otp|totp|mfa|2 ?fa|tfa) |one ?time|two ?factor|verification ?code|security ?code|auth(entication|enticator)? ?code|sms ?code`)

func isTOTP(typ string, auto []string, names string, maxLength int) bool {
	if !slices.Contains([]string{"text", "tel", "number", "password"}, typ) {
		return false
	}
	if maxLength > 0 && maxLength < 6 {
		return false
	}
	return slices.Contains(auto, "one-time-code") || totpName.MatchString(names)
}

// usernameName names a user, login, email, account or identifier, in
// words() form.
var usernameName = regexp.MustCompile(` (user|username|userid|uid|login|email|mail|account|identifier) `)

func isUsername(typ string, auto []string, names string) bool {
	if !slices.Contains([]string{"text", "email", "tel"}, typ) {
		return false
	}
	return slices.Contains(auto, "username") || slices.Contains(auto, "email") || usernameName.MatchString(names)
}
