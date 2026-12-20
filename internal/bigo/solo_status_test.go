package bigo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestSoloNoticesAndRoomEnd(t *testing.T) {
	const away = `{"tag":112,"others":[{"key":"ban_type","value":"0"},{"key":"op_type","value":1}]}`
	send := func(ws *websocket.Conn, payload any) {
		if err := sendRoomStatus(ws, 2584, map[string]any{"oriUri": "2060425", "payload": payload}); err != nil {
			t.Error(err)
		}
	}
	server := statusFixtureServer(t, func(ws *websocket.Conn) {
		for _, status := range []int{3, 4, 2, 5} {
			_ = sendRoomStatus(ws, 3608, map[string]int{"roomStatus": status})
		}
		for _, invalid := range []string{
			strings.Replace(away, "112", "113", 1),
			strings.Replace(away, "112", `112,"roomId":"55"`, 1),
			strings.Replace(away, "112", `112,"flag":4`, 1),
			strings.Replace(away, `"0"`, `"1"`, 1),
			strings.Replace(away, "op_type", "op", 1),
			strings.Replace(away, "]", `,{"key":"op_type","value":0}]`, 1),
		} {
			send(ws, invalid)
		}
		send(ws, map[string]any{"tag": 112, "text": away})
		send(ws, json.RawMessage(away))
		send(ws, strings.Replace(away, `"value":1`, `"value":"0"`, 1))
		_ = sendRoomStatus(ws, 3608, map[string]string{"roomStatus": "1"})
	}, func(ws *websocket.Conn) { send(ws, away) })
	defer server.Close()
	ws, err := dialRoomStatus(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	var got []SoloStatus
	err = receiveRoomStatus(t.Context(), ws, statusFixtureVisitor(), statusFixtureRoom, func(s SoloStatus) { got = append(got, s) })
	if !errors.Is(err, ErrRoomEnded) || !slices.Equal(got, []SoloStatus{SoloAway, SoloAway, SoloLive}) {
		t.Fatal(got, err)
	}
}

func TestSoloRoomEndDrainsVideoAfterAudioStops(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	session := &nativeMediaSession{ctx: ctx, cleanup: func() {}, workers: &sync.WaitGroup{}, events: make(chan nativeMediaFrame), failed: make(chan error), audio: &nativeMediaConn{}, video: &nativeMediaConn{video: true}}
	c := &nativeCapture{ctx: ctx, queue: newNativeFrameQueue(4096), done: make(chan struct{}), soloStatus: func() SoloStatus { return SoloEnded }}
	c.recovery.Refresh = func(context.Context) (Stream, error) { t.Error("reopened ended room"); return Stream{}, nil }
	defer c.queue.close()
	go c.receive(Stream{}, session)
	select {
	case session.failed <- &nativeTrackFailure{conn: session.audio, error: io.ErrUnexpectedEOF}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for i := range 5 {
		select {
		case session.events <- nativeMediaFrame{video: true, pts: uint32(i), dts: uint32(i)}:
		case <-c.done:
			t.Fatal("stopped before the video tail")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case session.failed <- &nativeTrackFailure{conn: session.video, error: io.ErrUnexpectedEOF}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	<-c.done
	for i := range 5 {
		f, err := c.queue.next(ctx)
		if err != nil || !f.video || f.pts != uint32(i) {
			t.Fatal(i, f, err)
		}
	}
	if _, err := c.queue.next(ctx); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}
