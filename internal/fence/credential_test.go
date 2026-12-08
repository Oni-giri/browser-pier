package fence

import "testing"

func TestClassifyCredentialField(t *testing.T) {
	in := func(typ string, f CredentialField) CredentialField {
		f.Tag, f.Type, f.Rendered = "input", typ, true
		if f.MaxLength == 0 {
			f.MaxLength = -1
		}
		return f
	}
	for _, c := range []struct {
		name string
		f    CredentialField
		want CredentialKind
	}{
		{"password", in("password", CredentialField{Name: "pw"}), CredentialPassword},
		{"current password", in("password", CredentialField{Autocomplete: "current-password"}), CredentialPassword},
		{"new password", in("password", CredentialField{Autocomplete: "new-password"}), ""},
		{"section and new password", in("password", CredentialField{Autocomplete: "section-signup New-Password"}), ""},
		{"password one-time code", in("password", CredentialField{Autocomplete: "one-time-code"}), CredentialTOTP},
		{"password named otp", in("password", CredentialField{Name: "otp"}), CredentialTOTP},

		{"username autocomplete", in("text", CredentialField{Autocomplete: "username"}), CredentialUsername},
		{"email autocomplete", in("email", CredentialField{Autocomplete: "email"}), CredentialUsername},
		{"webauthn username", in("text", CredentialField{Autocomplete: "username webauthn"}), CredentialUsername},
		{"by name", in("text", CredentialField{Name: "userName"}), CredentialUsername},
		{"by id", in("email", CredentialField{ID: "login-email"}), CredentialUsername},
		{"by label", in("text", CredentialField{Label: "Email or phone"}), CredentialUsername},
		{"by placeholder", in("tel", CredentialField{Placeholder: "Account number"}), CredentialUsername},
		{"identifier", in("text", CredentialField{Name: "identifier"}), CredentialUsername},
		{"search box", in("search", CredentialField{Name: "user"}), ""},
		{"plain text", in("text", CredentialField{Name: "q", Label: "Search"}), ""},
		{"username that is secret", in("text", CredentialField{Name: "user", Autocomplete: "one-time-code"}), CredentialTOTP},
		{"user secret token", in("text", CredentialField{Name: "user_token"}), ""},
		{"user pin", in("text", CredentialField{Label: "User PIN"}), ""},

		{"one-time-code", in("text", CredentialField{Autocomplete: "one-time-code"}), CredentialTOTP},
		{"totp name", in("tel", CredentialField{Name: "totpCode"}), CredentialTOTP},
		{"2fa id", in("number", CredentialField{ID: "2fa"}), CredentialTOTP},
		{"verification label", in("text", CredentialField{Label: "Verification code"}), CredentialTOTP},
		{"authenticator placeholder", in("text", CredentialField{Placeholder: "Authenticator code"}), CredentialTOTP},
		{"maxlength 6", in("text", CredentialField{Autocomplete: "one-time-code", MaxLength: 6}), CredentialTOTP},
		{"maxlength 8", in("text", CredentialField{Autocomplete: "one-time-code", MaxLength: 8}), CredentialTOTP},
		{"split digit box", in("text", CredentialField{Autocomplete: "one-time-code", MaxLength: 1}), ""},
		{"maxlength 5", in("tel", CredentialField{Name: "otp", MaxLength: 5}), ""},
		{"split password box named otp", in("password", CredentialField{Name: "otp_1", MaxLength: 1}), ""},
		{"split password box labelled", in("password", CredentialField{Label: "Verification code digit 1", MaxLength: 4}), ""},
		{"split password box unnamed", in("password", CredentialField{Name: "d1", MaxLength: 1}), ""},
		{"password with a maxlength", in("password", CredentialField{Name: "pin", MaxLength: 4}), CredentialPassword},
		{"email one-time-code", in("email", CredentialField{Autocomplete: "one-time-code"}), ""},
		{"promo code", in("text", CredentialField{Name: "promo_code"}), ""},

		{"disabled", in("password", CredentialField{Disabled: true}), ""},
		{"read-only", in("password", CredentialField{ReadOnly: true}), ""},
		{"not rendered", func() CredentialField { f := in("password", CredentialField{}); f.Rendered = false; return f }(), ""},
		{"in a frame", in("password", CredentialField{InIframe: true}), ""},
		{"closed shadow", in("password", CredentialField{InClosedShadow: true}), ""},
		{"textarea", func() CredentialField { f := in("", CredentialField{Name: "user"}); f.Tag = "textarea"; return f }(), ""},
		{"div", CredentialField{Tag: "div", Rendered: true, Label: "Password"}, ""},
	} {
		if got := ClassifyCredentialField(c.f); got != c.want {
			t.Errorf("%s: %+v = %q, want %q", c.name, c.f, got, c.want)
		}
	}
}
