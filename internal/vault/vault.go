// Package vault reads logins from the admin's password manager, so
// BrowserPier can fill them without an agent ever seeing them.
//
// One backend so far: Vaultwarden (or a Bitwarden server), through the
// personal API key of an account made for BrowserPier, reading only the
// logins shared with that account through an organization's collections.
//
// The client is BrowserPier's own, written from Bitwarden's security
// whitepaper and the protocol as observed on the wire. No code was copied
// from Bitwarden's clients (GPL-3.0) or from Vaultwarden (AGPL-3.0).
//
// What stays in memory while the orchestrator runs is the account's
// unlocked keys and an access token, never an item's values: those are
// fetched for each call, decrypted when asked for and dropped. Nothing of
// an item but its ID (and the label the admin gives it, outside this
// package) is stored, logged, exported or put in an error, and neither is
// any of the account's credentials.
package vault

import (
	"context"
	"errors"
	"time"
)

// Backend is a password manager BrowserPier reads logins from.
type Backend interface {
	// Test signs in afresh, unlocks the account and counts the logins it
	// can use, with what the admin should know about the setup.
	Test(ctx context.Context) (TestResult, error)
	// ListItems is every login BrowserPier can use, for the admin's
	// picker: names and addresses, never values.
	ListItems(ctx context.Context) ([]ItemSummary, error)
	// Summary is one login, as ListItems shows it. An item that is gone,
	// trashed, no longer shared or not a login is ErrUnavailable.
	Summary(ctx context.Context, id string) (ItemSummary, error)
	// GetSecret fetches one field of a login, decrypted, for the caller
	// to use at once and drop: it is never cached, here or anywhere.
	GetSecret(ctx context.Context, id string, field Field) (string, error)
}

// Field is one of a login's values.
type Field string

const (
	FieldUsername Field = "username"
	FieldPassword Field = "password"
	FieldTOTP     Field = "totp" // the TOTP secret, for ParseTOTP; never the code
)

// TestResult is what a connection test found.
type TestResult struct {
	// Items counts the logins BrowserPier can use.
	Items int
	// Collections counts the collections the account sees.
	Collections int
	// Warnings are what the admin should fix, in words.
	Warnings []string
}

// ItemSummary is a login as the admin's picker shows it: never a value,
// only whether each field is there.
type ItemSummary struct {
	ID   string
	Name string
	URIs []URI
	// HasUsername, HasPassword and HasTOTP say whether the field is set.
	HasUsername, HasPassword, HasTOTP bool
	// Reprompt is set when the item asks for the master password again
	// before it is used (Bitwarden's "Master password re-prompt").
	Reprompt bool
}

// LastError is the last vault error, for the admin: its words never hold
// a credential or an item's value.
type LastError struct {
	At      time.Time
	Message string
}

var (
	// ErrNotConfigured: the vault's URL, email, client ID, client secret
	// or master password isn't set.
	ErrNotConfigured = errors.New("the vault isn't set up")
	// ErrUnavailable: the item is gone, in the trash, no longer shared
	// with BrowserPier's account, or not a login.
	ErrUnavailable = errors.New("the login isn't available in the vault")
)

// unavailable is ErrUnavailable with the reason.
type unavailable struct{ why string }

func (u *unavailable) Error() string { return "the login isn't available in the vault: " + u.why }
func (u *unavailable) Unwrap() error { return ErrUnavailable }
