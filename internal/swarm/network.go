package swarm

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// IsPrivateNetworkIP allows loopback, private, shared (CGNAT) and link-local unicast IPs.
func IsPrivateNetworkIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || isLANIP(ip)
}

// isLANIP includes RFC1918, IPv6 ULA and the RFC6598 range used by Tailscale.
func isLANIP(ip net.IP) bool {
	v4 := ip.To4()
	return ip.IsPrivate() || (v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 0x40)
}

// Parse only the peer address supplied by the transport. Never resolve names
// or interpret forwarding headers as evidence of a private connection.
func remoteIP(remoteAddr string) net.IP {
	if peer, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return peer.Addr().AsSlice()
	}
	addr, _ := netip.ParseAddr(remoteAddr)
	return addr.AsSlice()
}

// IsPrivateRemoteAddr checks a numeric peer address with or without a port.
func IsPrivateRemoteAddr(remoteAddr string) bool {
	return IsPrivateNetworkIP(remoteIP(remoteAddr))
}

// IsLoopbackRemoteAddr restricts a numeric peer address to the local host.
func IsLoopbackRemoteAddr(remoteAddr string) bool {
	return remoteIP(remoteAddr).IsLoopback()
}

// DetectLANIPv4 returns the first up, non-loopback RFC1918 or CGNAT IPv4
// address, or the empty string if there is no suitable interface.
func DetectLANIPv4() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if network, ok := addr.(*net.IPNet); ok {
				if ip := network.IP.To4(); ip != nil && isLANIP(ip) {
					return ip.String()
				}
			}
		}
	}
	return ""
}

// ValidateHostURL accepts an HTTP(S) base URL, including a tunnel path prefix.
// Credentials, queries and fragments do not belong in the endpoint base.
func ValidateHostURL(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("swarm host must be an http:// or https:// URL with a host")
	}
	if u.User != nil || strings.ContainsAny(rawURL, "?#") {
		return "", errors.New("swarm host URL cannot contain credentials, query or fragment")
	}
	if strings.ContainsAny(u.Host, "[]") || strings.Contains(u.Hostname(), ":") {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Is6() || !strings.HasPrefix(u.Host, "[") {
			return "", errors.New("invalid swarm host IPv6 address")
		}
	}
	if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return "", errors.New("invalid swarm host port")
		}
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ResolveRemoteInfo builds client discovery metadata without consulting local state.
func ResolveRemoteInfo(hostURL, token string) (DaemonInfo, error) {
	base, err := ValidateHostURL(hostURL)
	if err != nil {
		return DaemonInfo{}, err
	}
	token = strings.Trim(token, " ")
	if token == "" || strings.ContainsFunc(token, unicode.IsSpace) || strings.ContainsFunc(token, unicode.IsControl) {
		return DaemonInfo{}, errors.New("remote swarm host requires a bearer token without whitespace or control characters")
	}
	return DaemonInfo{URL: base, Token: token}, nil
}
