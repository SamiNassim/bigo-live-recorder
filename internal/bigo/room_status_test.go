package bigo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bigo-live-recorder/internal/network"

	"golang.org/x/net/websocket"
)

const statusFixtureRoom = "8589934634"

func statusFixtureVisitor() roomVisitor {
	return roomVisitor{UID: json.RawMessage(`"900000001"`), Username: "0", Token: "synthetic-visitor###VER2", DeviceID: "synthetic-device"}
}

// The peer performs the actual challenge/login/join exchange over a local
// socket, so tests exercise ordering, framing, and cancellation together.
func statusFixtureServer(t *testing.T, events func(*websocket.Conn), beforeJoin ...func(*websocket.Conn)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		defer ws.Close()
		_ = ws.SetDeadline(time.Now().Add(5 * time.Second))
		send := func(uri int, body any) {
			t.Helper()
			if err := sendRoomStatus(ws, uri, body); err != nil {
				t.Error(err)
			}
		}
		receive := func(wantURI int) map[string]json.RawMessage {
			t.Helper()
			var message string
			if err := websocket.Message.Receive(ws, &message); err != nil {
				t.Error(err)
				return nil
			}
			prefix := fmt.Sprint(wantURI)
			if !strings.HasPrefix(message, prefix+"{") {
				t.Errorf("unexpected room event: wanted URI %d", wantURI)
				return nil
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(strings.TrimPrefix(message, prefix)), &fields); err != nil {
				t.Error(err)
			}
			return fields
		}
		// An event before this connection has joined must not end any room.
		send(3608, map[string]string{"roomStatus": "1"})
		send(256, map[string]string{"challenge": "synthetic-challenge"})
		challenge := receive(79108)
		if len(roomStatusText(challenge["sign"])) != 32 {
			t.Error("challenge signature missing")
		}
		login := receive(512279)
		if roomStatusText(login["uid"]) != "900000001" || roomStatusText(login["cookie"]) != "synthetic-visitor" || roomStatusText(login["clientType"]) != "7" {
			t.Error("incorrect visitor login")
		}
		send(512535, map[string]string{"res": "200"})
		join := receive(1304)
		if roomStatusText(join["roomId"]) != statusFixtureRoom || roomStatusText(join["deviceid"]) != "synthetic-device" {
			t.Error("joined the wrong room or device")
		}
		for _, event := range beforeJoin {
			event(ws)
		}
		send(1560, map[string]string{"resCode": "200", "roomId": statusFixtureRoom})
		events(ws)
	}))
}

func TestRoomEndPushOvertakingJoinResponseIsPreserved(t *testing.T) {
	server := statusFixtureServer(t, func(*websocket.Conn) {}, func(ws *websocket.Conn) {
		_ = sendRoomStatus(ws, 3608, map[string]string{"roomId": statusFixtureRoom, "roomStatus": "1"})
	})
	defer server.Close()
	ws, err := dialRoomStatus(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := receiveRoomStatus(t.Context(), ws, statusFixtureVisitor(), statusFixtureRoom, nil); !errors.Is(err, ErrRoomEnded) {
		t.Fatal("end event was lost while the room join was pending", err)
	}
}

func TestRoomStatusPushDistinguishesEndFromTemporaryAbsence(t *testing.T) {
	for _, ended := range []any{"1", 2, "5"} {
		t.Run(fmt.Sprint(ended), func(t *testing.T) {
			release, quiet := make(chan struct{}), make(chan struct{})
			server := statusFixtureServer(t, func(ws *websocket.Conn) {
				for _, status := range []any{"3", 4, "0", "99", nil} {
					if err := sendRoomStatus(ws, 3608, map[string]any{"roomId": statusFixtureRoom, "roomStatus": status}); err != nil {
						t.Error(err)
					}
				}
				_ = sendRoomStatus(ws, 3608, map[string]string{"roomId": "8589934635", "roomStatus": "1"})
				close(quiet)
				<-release
				// Older status events can omit the room ID; the connection
				// itself is bound to the single acknowledged room join.
				_ = sendRoomStatus(ws, 3608, map[string]any{"roomStatus": ended})
			})
			defer server.Close()
			ws, err := dialRoomStatus(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"))
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			result := make(chan error, 1)
			go func() { result <- receiveRoomStatus(t.Context(), ws, statusFixtureVisitor(), statusFixtureRoom, nil) }()
			<-quiet
			select {
			case err := <-result:
				close(release)
				t.Fatal("temporary absence or unrelated room ended capture", err)
			case <-time.After(30 * time.Millisecond):
			}
			close(release)
			select {
			case err := <-result:
				if !errors.Is(err, ErrRoomEnded) {
					t.Fatal("end push did not close the room", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("room remained open after an end push")
			}
		})
	}
}

func TestRoomStatusDisconnectAndCancellationNeverConfirmEnd(t *testing.T) {
	for _, cancelConnection := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelConnection), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := statusFixtureServer(t, func(ws *websocket.Conn) {
				if cancelConnection {
					cancel()
					var message string
					_ = websocket.Message.Receive(ws, &message)
				}
			})
			defer server.Close()
			ws, err := dialRoomStatus(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			if err := receiveRoomStatus(ctx, ws, statusFixtureVisitor(), statusFixtureRoom, nil); err == nil || errors.Is(err, ErrRoomEnded) {
				t.Fatal("lost connection was mistaken for broadcast end", err)
			}
		})
	}
}

func TestQuietRoomSubscriptionSendsOnlyTransportHeartbeat(t *testing.T) {
	server := statusFixtureServer(t, func(ws *websocket.Conn) {
		_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
		var message string
		if err := websocket.Message.Receive(ws, &message); err != nil {
			t.Error(err)
			return
		}
		if !strings.HasPrefix(message, "791{") {
			t.Error("quiet subscription sent a request instead of a heartbeat")
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(strings.TrimPrefix(message, "791")), &body); err != nil || roomStatusText(body["roomId"]) != "0" || len(body) != 6 {
			t.Error("heartbeat queried the monitored room")
		}
		_ = sendRoomStatus(ws, 3608, map[string]string{"roomStatus": "1"})
	})
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ws, err := dialRoomStatus(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := receiveRoomStatus(ctx, ws, statusFixtureVisitor(), statusFixtureRoom, nil); !errors.Is(err, ErrRoomEnded) {
		t.Fatal("quiet room subscription lost the end event", err)
	}
}

func TestRoomVisitorNeverUsesRealAccountTicketAndIsUniquePerRoom(t *testing.T) {
	devices := make(map[string]bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/studio/getWebSocketLink" || r.Method != http.MethodPost {
			t.Error("unexpected status or playback request")
		}
		if r.Header.Get("Cookie") != "" {
			t.Error("account cookie sent for anonymous subscription")
		}
		device := r.FormValue("deviceId")
		if len(device) != 32 || devices[device] {
			t.Error("visitor device identity was reused")
		}
		devices[device] = true
		fmt.Fprintf(w, `{"code":0,"data":{"userId":"900000001","userName":"0","uidToken":"synthetic-visitor","deviceId":%q,"realUser":{"userId":"900000002","uidToken":"synthetic-account"}}}`, device)
	}))
	defer server.Close()
	client := NewClient()
	client.base = server.URL
	client.Configure("synthetic-cookie", 0)
	for range 2 {
		visitor, err := client.roomVisitor(t.Context())
		if err != nil || roomStatusText(visitor.UID) != "900000001" || visitor.Token != "synthetic-visitor" {
			t.Fatal("observer used an account ticket", err)
		}
	}
}

func TestRoomStatusSocketUsesConfiguredProxy(t *testing.T) {
	var tunnels atomic.Int32
	peer := statusFixtureServer(t, func(ws *websocket.Conn) {
		_ = sendRoomStatus(ws, 3608, map[string]string{"roomStatus": "1"})
	})
	defer peer.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "events.example:80" {
			t.Error("room events bypassed proxy tunnel")
			return
		}
		tunnels.Add(1)
		remote, err := net.DialTimeout("tcp", strings.TrimPrefix(peer.URL, "http://"), time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer remote.Close()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		_ = rw.Flush()
		go func() { _, _ = io.Copy(remote, rw) }()
		_, _ = io.Copy(conn, remote)
	}))
	defer proxy.Close()
	route, err := network.New(network.Config{Enabled: true, URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer route.CloseIdleConnections()
	ctx := network.WithRoute(t.Context(), route)
	ws, err := dialRoomStatus(ctx, "ws://events.example/room-events")
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := receiveRoomStatus(ctx, ws, statusFixtureVisitor(), statusFixtureRoom, nil); !errors.Is(err, ErrRoomEnded) || tunnels.Load() != 1 {
		t.Fatal("room event subscription failed through proxy", err, tunnels.Load())
	}
}

func TestRoomEndPushStillWorksAfterIdleRecoveryBudgetIsExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		end := make(chan struct{})
		source := Stream{Alive: 1, UID: 900000001, RoomID: statusFixtureRoom, RoomKind: RoomAudioMultiGuest, native: &pJoinChannelRes{}}
		checks := 0
		r := &guestRoom{ctx: ctx, cancel: cancel, source: source, recovery: StreamRecovery{
			Refresh: func(context.Context) (Stream, error) { checks++; return source, nil },
			Room:    func(context.Context, Stream) (Stream, error) { return source, nil },
			RoomEnd: func(ctx context.Context, requested Stream) error {
				if requested.RoomID != source.RoomID {
					t.Error("subscribed to a different broadcast")
				}
				select {
				case <-end:
					return ErrRoomEnded
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}}
		r.lastMedia.Store(time.Now().UnixNano())
		var workers atomic.Int32
		go func() { defer workers.Add(1); r.watchMedia() }()
		go func() { defer workers.Add(1); r.watchEnd(source) }()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if checks != 3 || ctx.Err() != nil {
			t.Fatal("idle recovery changed its request budget or ended a live room", checks)
		}
		close(end)
		synctest.Wait()
		if workers.Load() != 2 || !errors.Is(r.err, ErrRoomEnded) || checks != 3 {
			t.Fatal("end push did not finish capture independently of polling", r.err, checks)
		}
	})
}
