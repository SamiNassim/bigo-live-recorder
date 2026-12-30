package bigo

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestEmptyNativeAudioKeepsSocketButDoesNotSupplyMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		conn := &nativeMediaConn{Conn: client, setupStarted: time.Now()}
		frames := make(chan nativeMediaFrame, 2)
		done := make(chan error, 1)
		go func() { done <- conn.receive(t.Context(), frames) }()
		send := func(body []byte) {
			t.Helper()
			if err := writeNativeTestPacket(server, 2, body); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		sample := nativeCaptureAudio(0).data
		send(nativeTestAudioPacket(sample))
		first := conn.lastPlayable.Load()
		<-frames
		for range 90 {
			time.Sleep(10 * time.Second)
			send(nativeTestAudioPacket(nil, nil))
		}
		if len(frames) != 0 || conn.lastPlayable.Load() != first {
			t.Fatal("empty packets were marked as playable audio")
		}
		send(nativeTestAudioPacket(sample))
		if len(frames) != 1 || !bytes.Equal((<-frames).data, sample) || conn.lastPlayable.Load() == first {
			t.Fatal("lost the first sample after a long mute")
		}
		// Corrupt non-empty payloads do not keep a stalled socket alive.
		time.Sleep(15 * time.Second)
		send(nativeTestAudioPacket([]byte{1, 2}))
		time.Sleep(6 * time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, errNativeAACFrame) {
				t.Fatal(err)
			}
		default:
			t.Fatal("corrupt audio disabled stall detection")
		}
	})
}

func TestNativeMutedStartAndUnmute(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	listen := func(serve func(net.Conn)) mediaProxy {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			if _, err := readNativePacket(conn); err == nil {
				serve(conn)
				io.Copy(io.Discard, conn)
			}
		}()
		return mediaProxy{ip: 0x0100007f, tcp: []uint16{uint16(l.Addr().(*net.TCPAddr).Port)}}
	}
	unmute := make(chan struct{})
	video := listen(func(conn net.Conn) {
		reply := binary.LittleEndian.AppendUint32(nil, 1234)
		writeNativeTestPacket(conn, 0x5a02, binary.LittleEndian.AppendUint64(reply, 0))
		for id := uint32(1); id <= 140; id++ {
			if writeNativeTestVideo(conn, nativeTestVideo(id, id == 1 || id == 120)) != nil {
				return
			}
		}
	})
	audio := listen(func(conn net.Conn) {
		writeNativeTestPacket(conn, 2, nativeTestAudioPacket(nil, nil))
		select {
		case <-ctx.Done():
			return
		case <-unmute:
		}
		for _, pts := range []uint32{40, 5500} {
			body := nativeTestAudioPacket(nativeCaptureAudio(pts).data)
			binary.LittleEndian.PutUint32(body[8:], pts)
			writeNativeTestPacket(conn, 2, body)
		}
	})
	source := Stream{Alive: 1, UID: 123, RoomID: "42", native: &pJoinChannelRes{source: 1234, sid: 42, video: []mediaProxy{video}, media: []mediaProxy{audio}}}
	c, err := newNativeCapture(ctx, source, StreamRecovery{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	part, err := c.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer part.Close()
	close(unmute)
	raw, err := io.ReadAll(part)
	if err != nil {
		t.Fatal(err)
	}
	first := nativeCapturePayloads(t, raw)
	if len(first[256]) < 137 || len(first[257]) != 0 {
		t.Fatal("video did not start independently of the muted track", len(first[256]), len(first[257]))
	}
	next, err := c.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !strings.Contains(next.Reason, "audio became available") {
		t.Fatal("missing audio transition", next.Reason)
	}
	// The second part is live. Read through the first audio access unit.
	var output bytes.Buffer
	packet := make([]byte, 188)
	for {
		if _, err := io.ReadFull(next, packet); err != nil {
			t.Fatal(err)
		}
		output.Write(packet)
		if (uint16(packet[1]&31)<<8 | uint16(packet[2])) == 257 {
			break
		}
	}
	second := nativeCapturePayloads(t, output.Bytes())
	if len(second[257]) != 1 || len(second[256]) == 0 || second[256][0][len(second[256][0])-1] != 120 {
		t.Fatal("did not resume with aligned audio and the preceding keyframe")
	}
}

func TestNativeAudioRetryBackoffKeepsVideoAndStopsOnVideoFailure(t *testing.T) {
	testNativeAudioRetryBackoff(t, false)
}

func TestNativeShortLivedAudioReplacementRefreshesOnceAfterBackoff(t *testing.T) {
	testNativeAudioRetryBackoff(t, true)
}

func testNativeAudioRetryBackoff(t *testing.T, rapid bool) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		video := &nativeMediaConn{video: true, setupStarted: time.Now()}
		audio := &nativeMediaConn{setupStarted: time.Now()}
		session := &nativeMediaSession{ctx: ctx, cleanup: cancel, workers: &sync.WaitGroup{}, video: video, audio: audio,
			events: make(chan nativeMediaFrame), failed: make(chan error, 1)}
		c := &nativeCapture{ctx: ctx, queue: newNativeFrameQueue(4096)}
		var refreshes []time.Duration
		if rapid {
			session.audioRetried = true
			c.recovery.Room = func(context.Context, Stream) (Stream, error) {
				refreshes = append(refreshes, time.Since(audio.setupStarted))
				return Stream{}, ErrOriginUnavailable
			}
		}
		defer c.queue.close()
		var order nativeMediaOrder
		defer order.close()
		emit := func(f nativeMediaFrame) {
			t.Helper()
			if err := order.add(f, c.queue.push); err != nil {
				t.Fatal(err)
			}
		}
		emit(nativeCaptureVideo(0, true, 5, 1))
		emit(nativeCaptureAudio(0))
		video.lastPlayable.Store(1)
		done := make(chan error, 1)
		go func() {
			// A route with no endpoints fails without touching the network.
			source := Stream{RoomID: "42", native: &pJoinChannelRes{}}
			done <- c.recoverAudio(&source, session, &order, audio.trackFailure(video, io.ErrUnexpectedEOF))
		}()
		for i := 1; i <= 130; i++ {
			time.Sleep(time.Second)
			video.lastPlayable.Store(int64(time.Since(video.setupStarted)) + 1)
			select {
			case session.events <- nativeCaptureVideo(uint32(i*1000), true, 5, byte(i)):
			case err := <-done:
				t.Fatal("audio retries stopped the video", err)
			}
		}
		lost := video.trackFailure(audio, io.ErrUnexpectedEOF)
		session.failed <- lost
		if err := <-done; err != lost {
			t.Fatal("did not escalate the video failure", err)
		}
		if rapid && (len(refreshes) != 1 || refreshes[0] != 10*time.Second) {
			t.Fatalf("want one room refresh after the first backoff, got %v", refreshes)
		}
		c.queue.finish(nil)
		for range 132 {
			if _, err := c.queue.next(ctx); err != nil {
				t.Fatal("lost media while audio was unavailable", err)
			}
		}
	})
}

func TestNativeMutedSplitAndAudioReturn(t *testing.T) {
	frames := []nativeMediaFrame{nativeCaptureVideo(0, true, 5, 1), nativeCaptureAudio(5)}
	// Simulate a size-independent split during a mute. The new keyframe is
	// followed by more than a full startup buffer before the next sample.
	for i := range 145 {
		frames = append(frames, nativeCaptureVideo(10000+uint32(i)*40, i == 0, 5, byte(i)))
	}
	frames = append(frames, nativeCaptureAudio(15770), nativeCaptureVideo(15800, false, 5, 145))
	c := nativeCaptureFixture(t, frames)
	c.splitInterval = 10 * time.Second
	for i, want := range []struct{ video, audio int }{{1, 1}, {145, 0}, {146, 1}} {
		part, err := c.Next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(part)
		part.Close()
		if err != nil {
			t.Fatal(err)
		}
		got := nativeCapturePayloads(t, raw)
		if len(got[256]) != want.video || len(got[257]) != want.audio {
			t.Fatalf("part %d has %d video frames and %d samples", i, len(got[256]), len(got[257]))
		}
	}
	if _, err := c.Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatal("audio return repeated a file", err)
	}
}

func TestNativeLongMuteBoundsRetainedKeyframes(t *testing.T) {
	c := nativeCaptureFixture(t, nil)
	for i := range 600 {
		if err := c.rememberVideo(nativeCaptureVideo(uint32(i)*2000, true, 5, byte(i))); err != nil {
			t.Fatal(err)
		}
		if len(c.gops) > 6 {
			t.Fatal("retained video grew throughout the mute")
		}
	}
}
