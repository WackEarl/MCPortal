package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/WackEarl/mcportal/internal/doctor"
)

// publicURLWarning is the warning logged at startup when MCPORTAL_PUBLIC_URL
// is a plain http:// address of another machine, or "" when it is not set, is
// https:// or points at this machine. The operator cookie is then not marked
// Secure and the operator password, the unlock links and the bot tokens
// that reach MCPortal through that address cross the network in clear text.
func publicURLWarning(publicURL string) string {
	u, err := url.Parse(publicURL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || doctor.ThisMachine(u.Hostname()) {
		return ""
	}
	return fmt.Sprintf("MCPORTAL_PUBLIC_URL %s is plain http://: the operator cookie is not marked Secure and passwords, unlock links and bot tokens cross the network in clear text; put TLS in front of MCPortal and use its https:// address (docs/deployment.md)", doctor.RedactURL(publicURL))
}
