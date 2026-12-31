package ccbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
)

var fakeIPRange = netip.MustParsePrefix("198.18.0.0/15")
var errFakeIP = errors.New("synthetic UN destination")

// Only the exact UN endpoint may consult a fixed public resolver, and only
// after the system resolver produced a synthetic address. TLS still uses
// the request host. Never send credentials or conversation data to DNS.
var unlidTransport = func() *http.Transport {
	tr := providerTransport.Clone()
	tr.DialContext = dialUnlid
	return tr
}()

func dialUnlid(ctx context.Context, network, addr string) (net.Conn, error) {
	if addr != "api.unlid.ai:443" {
		return nil, errDestination
	}
	dialer := net.Dialer{ControlContext: func(c context.Context, n, a string, conn syscall.RawConn) error {
		if ap, e := netip.ParseAddrPort(a); e == nil && fakeIPRange.Contains(ap.Addr().Unmap()) {
			return errFakeIP
		}
		return checkDestination(c, n, a, conn)
	}}
	conn, err := dialer.DialContext(ctx, network, addr)
	if !errors.Is(err, errFakeIP) {
		return conn, err
	}
	return dialPublicUnlid(ctx, network, lookupUnlid, (&net.Dialer{ControlContext: checkDestination}).DialContext)
}

func dialPublicUnlid(ctx context.Context, network string, lookup func(context.Context) ([]string, error), dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	ips, err := lookup(ctx)
	if err != nil {
		return nil, err
	}
	for _, raw := range ips {
		ip, e := netip.ParseAddr(raw)
		if e != nil || !ip.Is4() {
			continue
		}
		dst := netip.AddrPortFrom(ip, 443).String()
		if checkDestination(ctx, network, dst, nil) != nil {
			continue
		}
		c, e := dial(ctx, network, dst)
		if e == nil {
			return c, nil
		}
		err = e
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if err == nil {
		err = errDestination
	}
	return nil, err
}

var publicDNSClient = func() *http.Client {
	tr := providerTransport.Clone()
	tr.DialContext = func(ctx context.Context, n, a string) (net.Conn, error) {
		if a != "cloudflare-dns.com:443" {
			return nil, errDestination
		}
		return (&net.Dialer{ControlContext: checkDestination}).DialContext(ctx, n, "1.1.1.1:443")
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}()

func lookupUnlid(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://cloudflare-dns.com/dns-query?name=api.unlid.ai&type=A", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := publicDNSClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return unlidAnswers(resp.StatusCode, resp.Body)
}

func unlidAnswers(status int, r io.Reader) ([]string, error) {
	var result struct {
		Status int
		Answer []struct {
			Name string
			Type int
			Data string
		}
	}
	data, err := io.ReadAll(io.LimitReader(r, 16385))
	if err != nil || status != 200 || len(data) > 16384 || json.Unmarshal(data, &result) != nil || result.Status != 0 {
		return nil, errDestination
	}
	var ips []string
	for _, rr := range result.Answer {
		if rr.Type == 1 && (rr.Name == "api.unlid.ai." || rr.Name == "api.unlid.ai") {
			ips = append(ips, rr.Data)
			if len(ips) == 4 {
				break
			}
		}
	}
	if len(ips) == 0 {
		return nil, errDestination
	}
	return ips, nil
}
