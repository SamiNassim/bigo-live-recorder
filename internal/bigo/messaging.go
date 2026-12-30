package bigo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bigo-live-recorder/internal/bigolistener"
)

// Both the temporary visitor and the signed-in account use this wire format.
type webIdentity struct {
	UID      json.RawMessage `json:"userId"`
	Username string          `json:"userName"`
	Token    string          `json:"uidToken"`
	DeviceID string          `json:"deviceId"`
	ClientIP string          `json:"clientIp"`
}

// MessagingCredentials is an in-memory Linkd ticket issued from the web cookie.
// It is refreshed on reconnect, never saved as another account credential.
type MessagingCredentials struct {
	UID       uint32
	Username  string
	Cookie    []byte
	DeviceID  string
	Addresses []string
	Visitor   bigolistener.RoutingVisitor
}

// Messaging obtains the real account's ticket through the same rate-limited
// HTTP client and browser identity as playback. Guest credentials are never
// accepted as an authenticated listener identity.
func (c *Client) Messaging(ctx context.Context, deviceID string) (MessagingCredentials, error) {
	var response struct {
		Code int `json:"code"`
		Data struct {
			webIdentity
			RealUser  *webIdentity `json:"realUser"`
			Addresses []string     `json:"wssLinkd"`
		} `json:"data"`
	}
	if deviceID == "" {
		return MessagingCredentials{}, fmt.Errorf("BIGO listener device identity is empty")
	}
	if err := c.request(ctx, http.MethodPost, "/studio/getWebSocketLink", url.Values{"deviceId": {deviceID}}, &response); err != nil {
		return MessagingCredentials{}, err
	}
	user := response.Data.RealUser
	// Only realUser contains an authenticated account ticket. BIGO can return
	// "0" as that account's protocol username; it is not a guest marker.
	if response.Code != 0 || user == nil || strings.TrimSpace(user.Username) == "" {
		return MessagingCredentials{}, ErrLoginRequired
	}
	uid, err := strconv.ParseUint(roomStatusText(user.UID), 10, 32)
	if err != nil || uid == 0 || user.DeviceID == "" {
		return MessagingCredentials{}, fmt.Errorf("BIGO returned an incomplete real-account messaging identity")
	}
	cookie := messagingTicket(user.Token)
	if cookie == nil {
		return MessagingCredentials{}, fmt.Errorf("BIGO returned an invalid messaging ticket")
	}
	credentials := MessagingCredentials{UID: uint32(uid), Username: user.Username, Cookie: cookie,
		DeviceID: user.DeviceID, Addresses: response.Data.Addresses}
	credentials.Visitor = credentials.routingVisitor(response.Data.webIdentity)
	if credentials.Visitor.UID == 0 && len(credentials.Addresses) == 0 {
		// If BIGO omitted the guest, try once without the account cookie.
		// Keep the account ticket usable even if this optional request fails.
		guestCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		if guest, err := c.roomVisitor(guestCtx); err == nil {
			credentials.Visitor = credentials.routingVisitor(guest)
		}
		if err := ctx.Err(); err != nil {
			return MessagingCredentials{}, err
		}
	}
	return credentials, nil
}

// Never offer an account ticket or its UID to the visitor route service.
func (m MessagingCredentials) routingVisitor(guest webIdentity) bigolistener.RoutingVisitor {
	uid, err := strconv.ParseUint(roomStatusText(guest.UID), 10, 32)
	if err != nil || uid == 0 || uint32(uid) == m.UID || guest.DeviceID == "" || len(guest.DeviceID) > 65535 {
		return bigolistener.RoutingVisitor{}
	}
	ticket := messagingTicket(guest.Token)
	if ticket == nil || bytes.Equal(ticket, m.Cookie) {
		return bigolistener.RoutingVisitor{}
	}
	return bigolistener.RoutingVisitor{UID: uint32(uid), Cookie: ticket, DeviceID: guest.DeviceID}
}

func messagingTicket(raw string) []byte {
	token := strings.TrimSuffix(strings.TrimSpace(raw), "###VER2")
	cookie, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		cookie, err = base64.RawStdEncoding.DecodeString(token)
	}
	if err != nil || len(cookie) == 0 || len(cookie) > 65535 {
		return nil
	}
	return cookie
}
