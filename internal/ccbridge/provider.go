package ccbridge

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const defaultURL = "https://inference.compute.cheap/v1"
const completions = "/chat/completions"

var (
	hostLabel      = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	basePath       = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*$`)
	errDestination = errors.New("invalid private provider destination")
)

// A base URL is public metadata. Never accept credentials, parameters,
// escaped path components or a second authority in it.
func validBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 512 || !strings.HasPrefix(raw, "https://") || u.Scheme != "https" ||
		u.User != nil || u.Host == "" || u.Opaque != "" || (u.Port() != "" && u.Port() != "443") ||
		raw != "https://"+u.Host+u.Path || !basePath.MatchString(u.Path) {
		return false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	host := strings.ToLower(u.Hostname())
	labels := strings.Split(host, ".")
	if len(labels) < 2 || len(host) > 253 || strings.HasSuffix(u.Host, ":") || net.ParseIP(host) != nil {
		return false
	}
	for _, label := range labels {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	last := labels[len(labels)-1]
	switch last {
	case "local", "internal", "localhost", "lan", "home", "onion", "arpa":
		return false
	}
	return len(last) >= 2 && last[0] >= 'a' && last[0] <= 'z'
}

var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}
var globalIPv6 = netip.MustParsePrefix("2000::/3")

// ControlContext sees the resolved address on each actual connect, including
// dual-stack fallback. A second lookup cannot bypass the address check.
func checkDestination(_ context.Context, _, address string, _ syscall.RawConn) error {
	dst, err := netip.ParseAddrPort(address)
	if err != nil || dst.Port() != 443 {
		return errDestination
	}
	ip := dst.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return errDestination
	}
	for _, network := range specialNetworks {
		if network.Contains(ip) {
			return errDestination
		}
	}
	return nil
}

var providerTransport = &http.Transport{
	DialContext:       (&net.Dialer{ControlContext: checkDestination}).DialContext,
	ForceAttemptHTTP2: true,
	MaxIdleConns:      32,
	IdleConnTimeout:   90 * time.Second,
}

// Use a fresh socket per primary 1214 request. A blocked POST must not
// strand unrelated threads sharing a multiplexed connection. Clone the
// standard transport to preserve its trusted endpoint proxy and TLS policy.
var desktopTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = nil
	if tr.TLSClientConfig != nil {
		tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	tr.DisableKeepAlives = true
	tr.DialContext = guardUpload(tr.DialContext, uploadIdleLimit)
	return tr
}()

func providerClient(base string) *http.Client {
	// Preserve the existing trusted CC connection policy. User-configurable
	// destinations always use the restricted transport with no ambient proxy.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if base == unlidURL {
		client.Transport = unlidTransport
	} else if base != defaultURL {
		client.Transport = providerTransport
	}
	return client
}

func (b *Bridge) baseURL() string {
	if b.base == "" {
		return defaultURL
	}
	return b.base
}
func (b *Bridge) source() string {
	if b.textTarget().base == defaultURL {
		return "compute-cheap"
	}
	if name := strings.TrimSpace(b.providerName); name != "" && len(name) <= 128 && !strings.ContainsAny(name, "@/?#\\:") && !strings.Contains(strings.ToLower(name), "cck_") && !strings.Contains(name, b.textTarget().key) {
		return name
	}
	return "private-route"
}
