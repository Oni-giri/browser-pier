package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Oni-giri/browser-pier/internal/auth"
	"github.com/Oni-giri/browser-pier/internal/config"
	"github.com/Oni-giri/browser-pier/internal/db"
)

//nolint:gosec // usage text, not a credential
const tokenUsage = `usage:
  browserpier token create NAME [-profiles a,b] [-vault-fills]
                                         make an agent token and print it once
  browserpier token set ID -vault-fills=true|false
                                         let the agent ask for logins from the vault, or not
  browserpier token list                 list tokens (never the tokens themselves)
  browserpier token revoke ID

-vault-fills lets the agent ask you to fill passwords and 2FA codes from
the vault; each use still needs your approval unless you chose Always.
Off by default. Turning it off, or revoking the token, deletes the
token's standing approvals (Always).

For setups without the web UI, e.g. docker exec browserpier browserpier token create claude`

// tokenCommand manages agent tokens from the command line, against the
// database in BROWSERPIER_DATA_DIR.
func tokenCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(tokenUsage)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(cfg.DataDir, "browserpier.db"))
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	tokens := auth.NewTokens(d)

	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("create", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		scope := fs.String("profiles", "", "comma-separated profiles; all if empty")
		fills := fs.Bool("vault-fills", false, "may request logins from the vault")
		rest := args[1:]
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return errors.New(tokenUsage)
		}
		name := rest[0]
		if err := fs.Parse(rest[1:]); err != nil {
			return err
		}
		var list []string
		for _, p := range strings.Split(*scope, ",") {
			if p = strings.TrimSpace(p); p != "" {
				list = append(list, p)
			}
		}
		t, secret, err := tokens.CreateToken(ctx, auth.NewToken{Name: name, All: len(list) == 0, Profiles: list, VaultFills: *fills})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n\nToken %s (%s) for %s%s. It is shown only this once.\n", secret, t.ID, t.Name, scopeText(t), fillsText(t))
		return err
	case "set":
		// An open credential approval of a token whose vault fills are
		// turned off is cancelled by the running server within seconds
		// (its revocation watch), and never fills anything meanwhile: the
		// approval checks the token again first.
		fs := flag.NewFlagSet("set", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fills := fs.String("vault-fills", "", "true or false")
		if len(args) < 3 || strings.HasPrefix(args[1], "-") {
			return errors.New(tokenUsage)
		}
		if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 {
			return errors.New(tokenUsage)
		}
		on, err := strconv.ParseBool(*fills)
		if err != nil {
			return errors.New(tokenUsage)
		}
		if err := tokens.SetVaultFills(ctx, args[1], on); err != nil {
			return err
		}
		t, err := tokens.Get(ctx, args[1])
		if err != nil {
			return err
		}
		may := "may not"
		if t.VaultFills {
			may = "may"
		}
		_, err = fmt.Fprintf(out, "Token %s (%s) %s request logins from the vault.\n", t.ID, t.Name, may)
		return err
	case "list":
		all, err := tokens.List(ctx)
		if err != nil {
			return err
		}
		for _, t := range all {
			used := "never used"
			if !t.LastUsedAt.IsZero() {
				used = "last used " + t.LastUsedAt.Format("2006-01-02 15:04")
			}
			if _, err := fmt.Fprintf(out, "%s\t%s\t…%s\t%s%s\t%s\n", t.ID, t.Name, t.Hint, scopeText(t), fillsText(t), used); err != nil {
				return err
			}
		}
		return nil
	case "revoke":
		if len(args) != 2 {
			return errors.New(tokenUsage)
		}
		if err := tokens.Revoke(ctx, args[1]); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "Revoked %s.\n", args[1])
		return err
	}
	return errors.New(tokenUsage)
}

// fillsText says when a token may request logins from the vault.
func fillsText(t auth.Token) string {
	if t.VaultFills {
		return ", vault fills"
	}
	return ""
}

func scopeText(t auth.Token) string {
	if t.AllProfiles {
		return "all profiles"
	}
	return "profiles " + strings.Join(t.Profiles, ", ")
}
