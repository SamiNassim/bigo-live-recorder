package bigo

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bigo-live-recorder/internal/network"

	"golang.org/x/net/websocket"
)

const roomStatusEndpoint = "wss://wss.bigolive.tv/live/official/web"

// WatchRoomEnd subscribes to BIGO's room-status events. Each room uses a fresh
// visitor ticket, so observing multiple rooms cannot displace the shared native
// account login. Heartbeats keep the socket alive; they do not query room status.
func (c *Client) WatchRoomEnd(ctx context.Context, source Stream, report func(error)) error {
	return c.watchRoom(ctx, source, nil, report)
}

func (c *Client) watchRoom(ctx context.Context, source Stream, notify func(SoloStatus), report func(error)) error {
	if room, err := strconv.ParseUint(source.RoomID, 10, 64); err != nil || room == 0 {
		return errors.New("cannot subscribe to an invalid BIGO room")
	}
	delay := 2 * time.Second
	reported := false
	for ctx.Err() == nil {
		err := c.roomStatusSession(ctx, source.RoomID, notify)
		if errors.Is(err, ErrRoomEnded) {
			return err
		}
		if ctx.Err() != nil {
			break
		}
		if (!reported || notify != nil) && report != nil {
			report(err)
			reported = true
		}
		// Re-establish a failed event subscription, never inspect presence or
		// playback as a substitute for an end notification.
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		delay = min(30*time.Second, delay*2)
	}
	return ctx.Err()
}

type roomVisitor struct {
	UID      json.RawMessage `json:"userId"`
	Username string          `json:"userName"`
	Token    string          `json:"uidToken"`
	DeviceID string          `json:"deviceId"`
	ClientIP string          `json:"clientIp"`
}

func (c *Client) roomVisitor(ctx context.Context) (roomVisitor, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return roomVisitor{}, err
	}
	device := hex.EncodeToString(random[:])
	var response struct {
		Code int         `json:"code"`
		Data roomVisitor `json:"data"`
	}
	if err := c.requestWithLogin(ctx, http.MethodPost, "/studio/getWebSocketLink", url.Values{"deviceId": {device}}, &response, false); err != nil {
		return roomVisitor{}, err
	}
	v := response.Data
	uid, err := strconv.ParseUint(roomStatusText(v.UID), 10, 32)
	if response.Code != 0 || err != nil || uid == 0 || v.Token == "" || v.DeviceID == "" {
		return roomVisitor{}, errors.New("BIGO did not issue a room-event visitor ticket")
	}
	if v.Username == "" {
		v.Username = "0"
	}
	if v.ClientIP == "" {
		v.ClientIP = "0"
	}
	// realUser is deliberately absent from the response model. Only the
	// temporary top-level visitor identity may open this connection.
	return v, nil
}

func (c *Client) roomStatusSession(ctx context.Context, room string, notify func(SoloStatus)) error {
	visitor, err := c.roomVisitor(ctx)
	if err != nil {
		return err
	}
	ws, err := dialRoomStatus(ctx, roomStatusEndpoint)
	if err != nil {
		return err
	}
	defer ws.Close()
	return receiveRoomStatus(ctx, ws, visitor, room, notify)
}

func dialRoomStatus(ctx context.Context, endpoint string) (*websocket.Conn, error) {
	config, err := websocket.NewConfig(endpoint, Origin)
	if err != nil {
		return nil, err
	}
	address := config.Location.Host
	if config.Location.Port() == "" {
		port := "443"
		if config.Location.Scheme == "ws" {
			port = "80"
		}
		address = net.JoinHostPort(config.Location.Hostname(), port)
	}
	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, err := network.DialContext(dialCtx, "tcp", address, &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			conn.Close()
		}
	}()
	stop := context.AfterFunc(dialCtx, func() { conn.Close() })
	defer stop()
	deadline, _ := dialCtx.Deadline()
	_ = conn.SetDeadline(deadline)
	var stream io.ReadWriteCloser = conn
	if config.Location.Scheme == "wss" {
		secure := tls.Client(conn, &tls.Config{ServerName: config.Location.Hostname(), MinVersion: tls.VersionTLS12})
		if err := secure.HandshakeContext(dialCtx); err != nil {
			return nil, err
		}
		stream = secure
	}
	ws, err := websocket.NewClient(config, stream)
	if err != nil {
		return nil, err
	}
	_ = ws.SetDeadline(time.Time{})
	success = true
	return ws, nil
}

func roomStatusText(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	return string(raw)
}

func sendRoomStatus(ws *websocket.Conn, uri int, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return websocket.Message.Send(ws, strconv.Itoa(uri)+string(data))
}

func receiveRoomStatus(ctx context.Context, ws *websocket.Conn, visitor roomVisitor, room string, notify func(SoloStatus)) error {
	ws.MaxPayloadBytes = 1 << 20
	stop := context.AfterFunc(ctx, func() { ws.Close() })
	defer stop()
	pingCtx, cancelPing := context.WithCancel(ctx)
	defer cancelPing()
	var heartbeat <-chan struct{}
	defer func() {
		cancelPing()
		ws.Close()
		if heartbeat != nil {
			<-heartbeat
		}
	}()
	joined, loginSent, enterSent, pendingEnd := false, false, false, false
	var pendingNotice *SoloStatus
	setupDeadline := time.Now().Add(20 * time.Second)
	for {
		deadline := setupDeadline
		if joined {
			// A quiet subscription is valid. TCP keepalive detects a dead
			// transport; absence of room events must not trigger reconnects.
			deadline = time.Time{}
		}
		_ = ws.SetReadDeadline(deadline)
		var message string
		if err := websocket.Message.Receive(ws, &message); err != nil {
			return err
		}
		split := strings.IndexByte(message, '{')
		if split < 1 || split > 10 {
			continue
		}
		uri, err := strconv.Atoi(strings.TrimSpace(message[:split]))
		if err != nil {
			continue
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(message[split:]), &body); err != nil {
			return errors.New("BIGO returned an unreadable room event")
		}
		switch uri {
		case 256: // Native authentication challenge over the JSON gateway.
			if loginSent {
				return errors.New("BIGO repeated the room-event login challenge")
			}
			challenge := roomStatusText(body["challenge"])
			if len(challenge) < 8 {
				return errors.New("BIGO returned an incomplete room-event challenge")
			}
			timestamp := strconv.FormatInt(time.Now().Unix(), 10)
			// MD5 is mandated by this protocol challenge, not used for storage.
			sign := md5.Sum([]byte("60#4#5#" + timestamp + "#1#1#1#1#" + challenge[len(challenge)-8:]))
			if err := sendRoomStatus(ws, 79108, map[string]string{
				"appId": "60", "osType": "4", "clientVersion": "5", "timeStamp": timestamp,
				"nonce": "1", "reservedForSecurity": "1", "appSign": "1", "redundancy": "1", "sign": hex.EncodeToString(sign[:]),
			}); err != nil {
				return err
			}
			if err := sendRoomStatus(ws, 512279, map[string]any{
				"uid": roomStatusText(visitor.UID), "cookie": strings.TrimSuffix(visitor.Token, "###VER2"),
				"secret": "0", "userName": visitor.Username, "deviceId": visitor.DeviceID,
				"userFlag": "0", "status": "0", "password": "0", "sdkVersion": "0", "displayType": "0", "pbVersion": "0",
				"lang": "cn", "loginLevel": "0", "clientVersionCode": "0", "clientType": "7", "clientOsVer": "0",
				"netConf": map[string]string{"clientIp": visitor.ClientIP, "proxySwitch": "0", "proxyTimestamp": "0", "mcc": "0", "mnc": "0", "countryCode": "CN"},
			}); err != nil {
				return err
			}
			loginSent = true
		case 512535:
			if !loginSent || enterSent || roomStatusText(body["res"]) != "200" {
				return errors.New("BIGO rejected the room-event visitor login")
			}
			if err := sendRoomStatus(ws, 1304, map[string]any{
				"secretKey": "0", "seqId": strconv.FormatInt(time.Now().UnixMilli(), 10), "roomId": room,
				"reserver": "1", "clientVersion": "0", "clientType": "7", "version": "15", "deviceid": visitor.DeviceID, "other": []string{},
			}); err != nil {
				return err
			}
			enterSent = true
		case 1560:
			if !enterSent || joined || roomStatusText(body["resCode"]) != "200" {
				return errors.New("BIGO rejected the room-event subscription")
			}
			if id := roomStatusText(body["roomId"]); id != "" && id != room {
				return errors.New("BIGO acknowledged a different room-event subscription")
			}
			joined = true
			if pendingEnd || notify != nil && roomStatusText(body["roomStatus"]) == "1" {
				return ErrRoomEnded
			}
			if pendingNotice != nil {
				notify(*pendingNotice)
			}
			done := make(chan struct{})
			heartbeat = done
			go func() {
				defer close(done)
				ticker := time.NewTicker(10 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-pingCtx.Done():
						return
					case now := <-ticker.C:
						if err := sendRoomStatus(ws, 791, map[string]string{"status": "0", "seqid": strconv.FormatInt(now.UnixMilli(), 10), "flag": "0", "roomId": "0", "ownerStatus": "0", "micUid": "0"}); err != nil {
							ws.Close()
							return
						}
					}
				}
			}()
		case 2584:
			if notify != nil && enterSent {
				if status, ok := hostNotice(body, room); ok {
					if joined {
						notify(status)
					} else {
						pendingNotice = &status
					}
				}
			}
		case 3608:
			// This connection joined exactly one room. Reject an explicitly
			// different room; older status frames omit the room ID.
			if !enterSent || !matchesRoom(body, room) {
				continue
			}
			if notify != nil && roomStatusText(body["roomStatus"]) != "1" {
				continue
			}
			switch roomStatusText(body["roomStatus"]) {
			case "1", "2", "5":
				if joined {
					return ErrRoomEnded
				}
				// A push can overtake its join response. Preserve it until
				// that response establishes the requested subscription.
				pendingEnd = true
			case "3", "4":
				// Temporary departure and return never end the broadcast,
				// regardless of how long media has been quiet.
			}
		case 2328:
			return errors.New("BIGO closed the room-event visitor session")
		}
	}
}
