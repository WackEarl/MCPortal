package download

import (
	"context"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// maxURLBytes is the longest address that is accepted.
const maxURLBytes = 4096

// hostPattern makes the expression for an entry of the host list: "*" stands
// for one or more characters inside a label.
func hostPattern(pattern string) *regexp.Regexp {
	return regexp.MustCompile(`^` + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, `[a-z0-9-]+`) + `$`)
}

func (d *Downloader) hostAllowed(host string) bool {
	return slices.ContainsFunc(d.hosts, func(re *regexp.Regexp) bool { return re.MatchString(host) })
}

var plainHost = regexp.MustCompile(`^[a-z0-9.-]{1,253}$`)

// parseURL accepts an address only in the form in which it is used. Whatever
// would have to be rewritten is refused, so that an unlock rule on the argument
// compares the text that decides where the request goes. No error quotes the
// path or the query: signed addresses carry credentials there.
func (d *Downloader) parseURL(raw string) (*url.URL, error) {
	if len(raw) > maxURLBytes {
		return nil, refuse("the address is longer than %d bytes", maxURLBytes)
	}
	for i := range len(raw) {
		if raw[i] <= ' ' || raw[i] > '~' || raw[i] == '\\' {
			return nil, refuse("the address holds a character that must be percent-encoded")
		}
	}
	if !strings.HasPrefix(raw, "https://") {
		return nil, refuse("the address must start with https://")
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, refuse("the address cannot be read") // err quotes it
	case u.User != nil:
		return nil, refuse("the address must not hold a user name or password")
	case strings.Contains(raw, "#"):
		return nil, refuse("the address must not have a fragment (#)")
	case strings.Contains(u.Host, ":"):
		return nil, refuse("the address must not name a port or an IP address")
	case dotSegment(u.Path):
		return nil, refuse("the path of the address must not have the parts \".\" or \"..\" or a backslash")
	case !d.hostAllowed(u.Host):
		if plainHost.MatchString(u.Host) {
			return nil, refuse("the host %s is not on the list of allowed hosts", u.Host)
		}
		return nil, refuse("the host is not on the list of allowed hosts; write it in lower case")
	case u.String() != raw:
		return nil, refuse("the address is not in its normal form")
	}
	return u, nil
}

// dotSegment looks at the decoded path, so it finds %2e%2e and a%2f..%2fb too.
func dotSegment(path string) bool {
	return strings.Contains(path, `\`) || slices.ContainsFunc(strings.Split(path, "/"), func(s string) bool { return s == "." || s == ".." })
}

// redirectURL is the address that the Location header of an answer from base
// names. Its rules are those of parseURL, but it may be relative and may name
// port 443.
func (d *Downloader) redirectURL(base *url.URL, location string) (*url.URL, error) {
	ref, err := url.Parse(location)
	if err != nil || location == "" {
		return nil, refuse("the server redirects to an address that cannot be read")
	}
	if dotSegment(ref.Path) {
		return nil, refuse("redirect: the path of the address must not have the parts \".\" or \"..\" or a backslash")
	}
	next := base.ResolveReference(ref)
	next.Host = strings.TrimSuffix(next.Host, ":443")
	u, err := d.parseURL(next.String())
	if err != nil {
		return nil, refuse("redirect: %w", err)
	}
	return u, nil
}

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, p := range list {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// The special-purpose address registries of the IANA. Of IPv6 only the global
// unicast range is open at all.
var (
	closed4 = prefixes(
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	)
	open6 = netip.MustParsePrefix("2000::/3")
	// Protocol assignments (with Teredo), documentation, 6to4.
	closed6 = prefixes("2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")
)

// publicAddress reports whether ip is an address of the public internet. An
// IPv4 address inside an IPv6 one is judged as the IPv4 address.
func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	in := func(p netip.Prefix) bool { return p.Contains(ip) }
	if ip.Is4() {
		return !slices.ContainsFunc(closed4, in)
	}
	return ip.Zone() == "" && open6.Contains(ip) && !slices.ContainsFunc(closed6, in)
}

// checkAddress is the ControlContext of the dialer: it sees the address that
// the socket is about to connect to, so a name that resolves to something else
// the second time does not get past it.
func checkAddress(_ context.Context, _, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !publicAddress(ap.Addr()) {
		return errClosedAddress
	}
	return nil
}
