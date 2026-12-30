// Package bigolistener implements BIGO's authenticated native Linkd connection.
// Messaging credentials are issued from the user's web cookie on connection;
// no Android capture, browser process, or second saved account is required.
package bigolistener

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Session is an ephemeral messaging ticket, not a persisted account document.
type Session struct {
	UID            uint32
	Username       string
	Cookie         []byte
	DeviceID       string
	LinkdAddresses []string
	Visitor        RoutingVisitor
}

// LinkdAddresses tries the web response first, then current native routes.
// Retain the original hints for regions where discovery is unavailable.
func LinkdAddresses(advertised []string, discovered ...string) []string {
	// Reserve time in the connection deadline for the fallback addresses.
	const maxRoutes = 12
	result := make([]string, 0, maxRoutes+2)
	seen := make(map[string]bool)
	add := func(candidates []string, limit int) {
		for _, candidate := range candidates {
			if len(result) >= limit {
				break
			}
			if address, err := parseLinkdAddress(candidate); err == nil && !seen[address] {
				seen[address] = true
				result = append(result, address)
			}
		}
	}
	add(advertised, maxRoutes)
	add(discovered, maxRoutes)
	add([]string{"164.90.67.6:54953", "164.90.64.60:1299"}, maxRoutes+2)
	return result
}

func (s Session) Validate() error {
	if s.UID == 0 || strings.TrimSpace(s.Username) == "" {
		return errors.New("BIGO did not issue a real-account messaging identity; replace the web cookie")
	}
	if len(s.Cookie) == 0 || len(s.Cookie) > 65535 {
		return errors.New("BIGO messaging ticket is empty or too large")
	}
	if strings.TrimSpace(s.DeviceID) == "" || len(s.DeviceID) > 65535 || len(s.Username) > 65535 {
		return errors.New("BIGO messaging identity is incomplete or too large")
	}
	for _, value := range s.LinkdAddresses {
		if _, err := parseLinkdAddress(value); err == nil {
			return nil
		}
	}
	return errors.New("BIGO messaging identity has no valid Linkd address")
}

func parseLinkdAddress(value string) (string, error) {
	value = strings.TrimPrefix(strings.TrimSpace(value), "/")
	host, portText, err := net.SplitHostPort(value)
	if err != nil || strings.TrimSpace(host) == "" {
		return "", fmt.Errorf("invalid Linkd address %q", value)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid Linkd port in %q", value)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}
