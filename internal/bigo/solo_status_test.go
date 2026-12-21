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
	"testing/synctest"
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
	c := &nativeCapture{ctx: ctx, queue: newNativeFrameQueue(4096), done: make(chan struct{}), solo: SoloSubscription{Status: func() SoloStatus { return SoloEnded }}}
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

func TestSoloHoldDoesNotExpireOrRefresh(t *testing.T) {
	for _, outcome := range []string{"different room", "ended", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				session := &nativeMediaSession{ctx: ctx, cleanup: func() {}, workers: &sync.WaitGroup{}, events: make(chan nativeMediaFrame), failed: make(chan error, 1)}
				session.waiting = []nativeMediaFrame{nativeCaptureVideo(1000, true, 5, 1), nativeCaptureAudio(1010), nativeCaptureVideo(1040, false, 5, 2)}
				session.failed <- io.ErrUnexpectedEOF
				c := &nativeCapture{ctx: ctx, cancel: cancel, session: session, queue: newNativeFrameQueue(4096), done: make(chan struct{})}
				defer c.Close()
				status := SoloAway
				wake := make(chan struct{})
				c.solo = SoloSubscription{Status: func() SoloStatus { return status }, Wait: func(ctx context.Context) SoloStatus {
					select {
					case <-ctx.Done():
						return SoloEnded
					case <-wake:
						return status
					}
				}}
				refreshes := 0
				c.recovery.Refresh = func(context.Context) (Stream, error) { refreshes++; return Stream{Alive: 1, RoomID: "202"}, nil }
				go c.receive(Stream{Alive: 1, RoomID: "101"}, session)
				part, err := c.Next(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer part.Close()
				finished := make(chan error, 1)
				go func() { _, err := io.Copy(io.Discard, part); finished <- err }()
				time.Sleep(12 * time.Minute)
				synctest.Wait()
				select {
				case <-finished:
					t.Fatal("recording file closed while away")
				default:
				}
				if refreshes != 0 {
					t.Fatal("checked playback while away")
				}
				switch outcome {
				case "cancel":
					cancel()
				case "ended":
					status = SoloEnded
					close(wake)
				case "different room":
					status = SoloLive
					close(wake)
				}
				<-c.done
				if err := <-finished; err != nil && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if (outcome == "different room" && refreshes != 1) || (outcome != "different room" && refreshes != 0) {
					t.Fatal("unexpected playback requests", refreshes)
				}
			})
		})
	}
}

func TestSoloReturnKeepsOnePartAndSkipsAbsence(t *testing.T) {
	for _, stamp := range []uint32{20, 721000} {
		c := nativeCaptureFixture(t, []nativeMediaFrame{
			nativeCaptureVideo(1000, true, 5, 1), nativeCaptureAudio(1010),
			nativeCaptureVideo(1040, false, 5, 2), nativeCaptureAudio(1050),
			{reset: true, resume: true},
			nativeCaptureVideo(stamp, true, 5, 3), nativeCaptureAudio(stamp + 10),
			nativeCaptureVideo(stamp+40, false, 5, 4), nativeCaptureAudio(stamp + 50),
		})
		c.splitInterval = time.Minute
		part, err := c.Next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(part)
		part.Close()
		if err != nil {
			t.Fatal(err)
		}
		packets := nativeCapturePayloads(t, data)
		if len(packets[256]) != 4 || len(packets[257]) != 4 {
			t.Fatal("lost packets at host return")
		}
		if c.clock.lastPTS <= 90*50 || c.clock.lastPTS > 90*150 {
			t.Fatal("unexpected duration in 90 kHz ticks", c.clock.lastPTS)
		}
		if _, err := c.Next(t.Context()); !errors.Is(err, io.EOF) {
			t.Fatal("opened another file", err)
		}
	}
}

func TestSoloWriterRecoveryWaitsForReturnAndUsesKnownRoom(t *testing.T) {
	for _, outcome := range []string{"ended", "new room", "offline", "cancel", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				source := Stream{Alive: 1, UID: 123, RoomID: "101"}
				status := SoloAway
				wake := make(chan struct{})
				solo := SoloSubscription{
					Status: func() SoloStatus { return status },
					Wait: func(ctx context.Context) SoloStatus {
						select {
						case <-wake:
							return status
						case <-ctx.Done():
							return SoloEnded
						}
					},
				}
				lookups := 0
				recovery := StreamRecovery{
					Refresh: func(context.Context) (Stream, error) { t.Error("unexpected playback check"); return Stream{}, nil },
					Room: func(ctx context.Context, s Stream) (Stream, error) {
						lookups++
						if s.RoomID != source.RoomID || s.UID != source.UID {
							t.Error("wrong native room")
						}
						if _, ok := ctx.Deadline(); !ok {
							t.Error("missing lookup deadline")
						}
						switch outcome {
						case "new room":
							return Stream{Alive: 1, RoomID: "202", UID: 123}, nil
						case "timeout":
							return Stream{}, context.DeadlineExceeded
						default:
							return Stream{}, nil
						}
					},
				}
				done := make(chan error, 1)
				go func() { _, err := recovery.ReopenSolo(ctx, source, solo, 0); done <- err }()
				time.Sleep(8 * time.Minute)
				synctest.Wait()
				if lookups != 0 {
					t.Fatal("polled while away")
				}
				want, attempts := ErrRoomEnded, 0
				switch outcome {
				case "cancel":
					cancel()
				case "ended":
					status = SoloEnded
					close(wake)
				default:
					status = SoloLive
					attempts = 1
					if outcome == "new room" {
						want = ErrRoomModeChanged
					}
					if outcome == "timeout" {
						want = context.DeadlineExceeded
						attempts = nativeRecoveryAttempts
					}
					close(wake)
				}
				if err := <-done; !errors.Is(err, want) || lookups != attempts {
					t.Fatal(err, lookups)
				}
			})
		})
	}
}
