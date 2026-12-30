package main

import (
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

// extraArguments reports whether rest, what is left of the command line after
// the flags, holds anything, and says so with the usage of the command. A
// command without positional arguments must not ignore one: "validate new.json"
// would check another file than the operator thinks.
func extraArguments(stderr io.Writer, rest []string, usage string) bool {
	if len(rest) == 0 {
		return false
	}
	fmt.Fprintf(stderr, "unexpected argument %q\n%s\n", rest[0], strings.TrimSuffix(usage, "\n")) //nolint:gosec // len(rest) > 0 is checked above
	return true
}

// foreignOption returns the first option that was given but is not in takes, as
// "--name", or "". It is for subcommands that share one flag set.
func foreignOption(fs *flag.FlagSet, takes []string) string {
	found := ""
	fs.Visit(func(f *flag.Flag) {
		if found == "" && !slices.Contains(takes, f.Name) {
			found = "--" + f.Name
		}
	})
	return found
}
