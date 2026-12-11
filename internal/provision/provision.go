// Package provision creates credentials at start from files: the operator
// password and the tokens of bots. An operator hands the secrets over as
// files (for example container secrets), nobody has to run a command in the
// container or copy a value out of it.
//
// Provisioning only ever creates. A password or bot that exists is left as
// it is, so it is safe at every start and never overwrites what an operator
// changed with "mcportal passwd" or "mcportal token rotate". Secret values
// are never logged, printed or returned in an error.
package provision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

// Actor is the audit actor of everything provisioning creates.
const Actor = "provision"

// Options say what to provision.
type Options struct {
	// OperatorPasswordFile is the file with the operator password; "" means
	// none.
	OperatorPasswordFile string
	// Bots are the bots with a token file, from "provision.bots".
	Bots []config.ProvisionBot
	// ChildUID and ChildGID (MCPORTAL_CHILD_UID/GID) are used for the
	// permission warnings; nil when not set.
	ChildUID, ChildGID *uint32
}

// Empty reports whether there is nothing to provision.
func (o Options) Empty() bool { return o.OperatorPasswordFile == "" && len(o.Bots) == 0 }

// Store is what Run needs from the store.
type Store interface {
	GetOperator(ctx context.Context) (store.Operator, error)
	InitPassword(ctx context.Context, hash, actor string) (bool, error)
	EnsureClient(ctx context.Context, name, tokenHash, prefix, actor string) (store.EnsureResult, error)
}

// plan is Options with the files read and checked.
type plan struct {
	passwordFile string
	password     string
	bots         []botPlan
}

type botPlan struct {
	name, file, hash, prefix string
}

// prepare reads and checks every file. It returns all warnings and all
// problems, so that one run shows everything that is wrong; a plan is only
// usable when there is no problem.
func prepare(opts Options) (p plan, warnings []string, problems []error) {
	if f := opts.OperatorPasswordFile; f != "" {
		secret, warning, err := ReadSecretFile(f, opts.ChildUID, opts.ChildGID)
		if err == nil {
			err = auth.ValidatePassword(secret)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("MCPORTAL_OPERATOR_PASSWORD_FILE: %w", err))
		} else {
			p.passwordFile, p.password = f, secret
		}
		if warning != "" {
			warnings = append(warnings, "MCPORTAL_OPERATOR_PASSWORD_FILE: "+warning)
		}
	}
	owner := map[string]string{} // token hash -> bot
	for _, b := range opts.Bots {
		label := "provision.bots." + b.Name + ".tokenFile"
		secret, warning, err := ReadSecretFile(b.TokenFile, opts.ChildUID, opts.ChildGID)
		var hash, prefix string
		if err == nil {
			hash, prefix, err = auth.ParseToken(secret)
		}
		if warning != "" {
			warnings = append(warnings, label+": "+warning)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", label, err))
			continue
		}
		if first, dup := owner[hash]; dup {
			problems = append(problems, fmt.Errorf("%s: the token is the same as the one of bot %q; every bot needs its own", label, first))
			continue
		}
		owner[hash] = b.Name
		p.bots = append(p.bots, botPlan{name: b.Name, file: b.TokenFile, hash: hash, prefix: prefix})
	}
	return p, warnings, problems
}

// Check reads the files without touching the store and returns what Run
// would warn about and what would make it fail. Neither contains a secret.
func Check(opts Options) (warnings []string, problems []error) {
	_, warnings, problems = prepare(opts)
	return warnings, problems
}

// Run provisions the operator password and the bots' tokens. Nothing is
// created when any file is unusable: the error lists every problem. It logs
// what it did (never a value).
func Run(ctx context.Context, log *slog.Logger, db Store, opts Options) error {
	p, warnings, problems := prepare(opts)
	for _, w := range warnings {
		log.Warn(w)
	}
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	if p.password != "" {
		if err := provisionPassword(ctx, log, db, p); err != nil {
			return err
		}
	}
	for _, b := range p.bots {
		if err := provisionBot(ctx, log, db, b); err != nil {
			return err
		}
	}
	return nil
}

func provisionPassword(ctx context.Context, log *slog.Logger, db Store, p plan) error {
	if _, err := db.GetOperator(ctx); err == nil {
		log.Info("operator password already set, skipping", "file", p.passwordFile)
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("provisioning the operator password: %w", err)
	}
	hash, err := auth.HashPassword(p.password)
	if err != nil {
		return fmt.Errorf("provisioning the operator password: %w", err)
	}
	created, err := db.InitPassword(ctx, hash, Actor)
	if err != nil {
		return fmt.Errorf("provisioning the operator password: %w", err)
	}
	if !created { // set by someone else since the check
		log.Info("operator password already set, skipping", "file", p.passwordFile)
		return nil
	}
	log.Info("operator password set from file", "file", p.passwordFile)
	return nil
}

func provisionBot(ctx context.Context, log *slog.Logger, db Store, b botPlan) error {
	res, err := db.EnsureClient(ctx, b.name, b.hash, b.prefix, Actor)
	if err != nil {
		return fmt.Errorf("provisioning bot %s: %w", b.name, err)
	}
	switch res {
	case store.ClientCreated:
		log.Info("bot created with the token from its file", "bot", b.name, "file", b.file)
	case store.ClientUnchanged:
		log.Info("bot already exists, skipping", "bot", b.name, "file", b.file)
	case store.ClientOtherToken:
		log.Warn(`bot already exists with another token than its file; not changed (use "mcportal token rotate" or fix the file)`, "bot", b.name, "file", b.file)
	case store.ClientRevoked:
		log.Warn("bot is revoked; not enabled again (create a new one with \"mcportal token create\")", "bot", b.name, "file", b.file)
	}
	return nil
}
