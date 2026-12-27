package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/store"
)

//nolint:gosec // G101: usage text, not a credential
const tokenUsage = `usage:
  mcportal token create BOT   create a bot and print its token once
  mcportal token list         list the bots
  mcportal token rotate BOT   replace the token of a bot and print it once
  mcportal token revoke BOT   disable a bot
  mcportal token rename OLD NEW [--config FILE] [--yes]
                              give a bot a new name; the token stays
`

// tokenCmd manages the bots' Bearer tokens. Only their SHA-256 is stored;
// a token is shown once, when it is created or rotated.
func tokenCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) > 0 && args[0] == "rename" {
		return tokenRenameCmd(ctx, args[1:], stdout, stderr, getenv)
	}
	var sub, bot string
	switch {
	case len(args) == 1 && args[0] == "list":
		sub = "list"
	case len(args) == 2 && (args[0] == "create" || args[0] == "rotate" || args[0] == "revoke"):
		sub, bot = args[0], args[1]
		if !auth.ValidBotName(bot) {
			fmt.Fprintln(stderr, "bot names use a-z, 0-9, _ and -, start with a letter or digit and have at most 64 characters")
			return 2
		}
	default:
		fmt.Fprint(stderr, tokenUsage)
		return 2
	}
	env, err := openCLI(ctx, getenv, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()
	switch sub {
	case "list":
		clients, err := env.db.ListClients(ctx)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "BOT\tTOKEN PREFIX\tCREATED\tLAST USED\tSTATE")
		for _, c := range clients {
			used, state := "never", "active"
			if !c.LastUsedAt.IsZero() {
				used = c.LastUsedAt.Format(time.RFC3339)
			}
			if c.Disabled {
				state = "revoked"
			}
			fmt.Fprintf(tw, "%s\t%s…\t%s\t%s\t%s\n", c.Name, c.Prefix, c.CreatedAt.Format(time.RFC3339), used, state)
		}
		if err := tw.Flush(); err != nil {
			return 1
		}
		return 0
	case "revoke":
		if err := env.db.RevokeClient(ctx, bot, "cli"); err != nil {
			return clientErr(stderr, bot, err)
		}
		fmt.Fprintf(stdout, "revoked %s\n", bot)
		return 0
	}
	token, hash, prefix := auth.NewToken()
	if sub == "create" {
		err = env.db.CreateClient(ctx, bot, hash, prefix, "cli")
	} else {
		err = env.db.RotateClient(ctx, bot, hash, prefix, "cli")
	}
	if err != nil {
		return clientErr(stderr, bot, err)
	}
	fmt.Fprintf(stderr, "token for %s (shown only now; send it as \"Authorization: Bearer <token>\"):\n", bot)
	fmt.Fprintln(stdout, token)
	return 0
}

func clientErr(stderr io.Writer, bot string, err error) int {
	switch {
	case errors.Is(err, store.ErrExists):
		fmt.Fprintf(stderr, "bot %s exists; use \"mcportal token rotate %s\" for a new token\n", bot, bot)
	case errors.Is(err, store.ErrNotFound):
		fmt.Fprintf(stderr, "no active bot %s\n", bot)
	default:
		fmt.Fprintln(stderr, err)
	}
	return 1
}
