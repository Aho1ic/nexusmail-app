package main

import (
	"context"
	"fmt"
	"io"
	"slices"

	"nexusmail/internal/config"
	"nexusmail/internal/repository/sqlite"
)

const usage = `nexusmail                   runs the server
nexusmail login-code off    signing in no longer asks for a code of the authenticator app
`

// command does one thing beside the running server and returns the process's exit code. It is for somebody with access to the
// machine: with Docker, "docker compose exec nexusmail nexusmail login-code off".
func command(ctx context.Context, args []string, out io.Writer) int {
	if !slices.Equal(args, []string{"login-code", "off"}) {
		_, _ = fmt.Fprint(out, usage)
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		_, _ = fmt.Fprintln(out, "the server's settings cannot be read:", err)
		return 1
	}
	repo, err := sqlite.Open(cfg.DatabasePath)
	if err != nil {
		_, _ = fmt.Fprintln(out, "the database cannot be opened:", err)
		return 1
	}
	defer func() { _ = repo.Close() }()
	was, err := repo.DeleteSignInCode(ctx)
	switch {
	case err != nil:
		_, _ = fmt.Fprintln(out, "the sign-in code could not be turned off:", err)
		return 1
	case !was:
		_, _ = fmt.Fprintln(out, "signing in does not ask for a code; nothing was changed")
	default:
		_, _ = fmt.Fprintln(out, "signing in no longer asks for a code; turn it on again in the web settings")
	}
	return 0
}
