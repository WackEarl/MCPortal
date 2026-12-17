package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/doctor"
)

// doctorCmd checks the installation. Exit code 0: nothing failed (warnings
// are possible); 1: at least one check failed; 2: unusable settings.
func doctorCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, `usage: mcportal doctor   (see "mcportal doctor --help")`)
		return 2
	}
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "settings:", err)
		return 2
	}
	fmt.Fprintln(stdout, "mcportal", version)
	// A config that cannot be loaded is a finding of "mcportal validate";
	// the doctor then has no bots to check.
	cfg, _ := config.Load(ctx, settings.ConfigPath, os.LookupEnv, settings.ParseOptions()...)
	rs := doctor.Run(ctx, doctor.Env{Settings: settings, Getenv: getenv, Euid: os.Geteuid(), Provision: provisionOptions(settings, cfg)})
	for _, r := range rs {
		fmt.Fprintf(stdout, "%-5s %s: %s\n", r.Level, r.Check, r.Detail)
	}
	if doctor.Failed(rs) {
		return 1
	}
	return 0
}

// healthTimeout bounds the health check; the container runtime's own
// timeout should be a bit longer.
const healthTimeout = 3 * time.Second

// healthcheckCmd asks the running server on MCPORTAL_LISTEN for /livez. It
// is the image's HEALTHCHECK, so it needs no shell or curl in the image.
func healthcheckCmd(ctx context.Context, args []string, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, `usage: mcportal healthcheck   (see "mcportal healthcheck --help")`)
		return 2
	}
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "settings:", err)
		return 2
	}
	u, err := livezURL(settings.Listen)
	if err != nil {
		fmt.Fprintln(stderr, "MCPORTAL_LISTEN:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		fmt.Fprintln(stderr, "healthcheck:", err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, "healthcheck:", err)
		return 1
	}
	_ = resp.Body.Close() // only the status matters
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(stderr, "healthcheck:", resp.Status)
		return 1
	}
	return 0
}

// livezURL turns the listen address into the URL of /livez on the local
// host: an empty or unspecified host is reached via loopback.
func livezURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/livez", nil
}
