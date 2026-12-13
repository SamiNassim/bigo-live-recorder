package bigo

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestIdleGuestRoomHonorsOfflineStatusWithoutWaitingForTicketExpiry(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		refreshErr error
		resumed    bool
		ended      bool
	}{
		{name: "offline with a stale native ticket", body: `{"alive":0,"uid":900000001}`, ended: true},
		{name: "quiet room still broadcasting", body: `{"alive":1,"uid":900000001}`},
		{name: "missing status", body: `{"uid":900000001}`},
		{name: "missing broadcaster", body: `{"alive":0}`},
		{name: "wrong broadcaster", body: `{"alive":0,"uid":900000002}`},
		{name: "login required", body: `{"alive":0,"uid":900000001,"needLogin":true}`},
		{name: "request timed out", body: `{"alive":0,"uid":900000001}`, refreshErr: context.DeadlineExceeded},
		{name: "media resumed during check", body: `{"alive":0,"uid":900000001}`, resumed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source := Stream{Alive: 1, UID: 900000001, RoomID: "8589934634", RoomKind: RoomAudioMultiGuest, native: &pJoinChannelRes{}}
			refreshes, tickets := 0, 0
			r := &guestRoom{ctx: ctx, source: source}
			r.lastMedia.Store(time.Now().Add(-2 * time.Minute).UnixNano())
			r.recovery = StreamRecovery{Refresh: func(context.Context) (Stream, error) {
				refreshes++
				if tc.resumed {
					r.lastMedia.Store(time.Now().UnixNano())
				}
				var fresh Stream
				if err := json.Unmarshal([]byte(tc.body), &fresh); err != nil {
					t.Fatal(err)
				}
				return fresh, tc.refreshErr
			}, Room: func(context.Context, Stream) (Stream, error) {
				tickets++
				return source, nil
			}}
			_, err := r.refresh()
			if errors.Is(err, ErrRoomEnded) != tc.ended || refreshes != 1 {
				t.Fatal("incorrect idle-room outcome", err, refreshes)
			}
			if tc.ended && tickets != 0 {
				t.Fatal("offline status was replaced by a stale room ticket")
			}
		})
	}
}

func TestExistingIdleWatchEndsCaptureAfterOfflineResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		source := Stream{Alive: 1, UID: 900000001, RoomID: "8589934634", RoomKind: RoomAudioMultiGuest, native: &pJoinChannelRes{}}
		refreshes, tickets := 0, 0
		r := &guestRoom{ctx: ctx, cancel: cancel, source: source, recovery: StreamRecovery{
			Refresh: func(context.Context) (Stream, error) {
				refreshes++
				var offline Stream
				if err := json.Unmarshal([]byte(`{"alive":0,"uid":900000001}`), &offline); err != nil {
					t.Fatal(err)
				}
				return offline, nil
			},
			Room: func(context.Context, Stream) (Stream, error) {
				tickets++
				return source, nil
			},
		}}
		r.lastMedia.Store(time.Now().UnixNano())
		done := make(chan struct{})
		go func() { defer close(done); r.watchMedia() }()
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("existing recovery watchdog kept an offline room open")
		}
		if !errors.Is(r.err, ErrRoomEnded) || refreshes != 1 || tickets != 0 {
			t.Fatal("offline recovery failed or issued extra requests", r.err, refreshes, tickets)
		}
	})
}

func TestGuestRoomEndRequiresNativeConfirmation(t *testing.T) {
	for _, test := range []struct {
		name              string
		web               Stream
		webErr, nativeErr error
		ended             bool
	}{
		{name: "web offline but native room exists", web: Stream{}},
		{name: "new room lookup failed while previous room exists", webErr: ErrRoomEnded},
		{name: "native room disappeared", web: Stream{}, nativeErr: ErrRoomEnded, ended: true},
		{name: "native timeout is not an end", web: Stream{}, nativeErr: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source := Stream{Alive: 1, UID: 900000001, RoomID: "8589934634", RoomKind: RoomHybridMultiGuest, native: &pJoinChannelRes{}}
			calls := 0
			r := &guestRoom{ctx: ctx, source: source, recovery: StreamRecovery{Refresh: func(context.Context) (Stream, error) { return test.web, test.webErr }, Room: func(_ context.Context, requested Stream) (Stream, error) {
				calls++
				if requested.RoomID != source.RoomID {
					t.Error("verified the wrong broadcast")
				}
				return source, test.nativeErr
			}}}
			fresh, err := r.refresh()
			if errors.Is(err, ErrRoomEnded) != test.ended || calls != 1 {
				t.Fatal("incorrect end confirmation", fresh, err, calls)
			}
			if test.nativeErr == nil && (err != nil || fresh.RoomID != source.RoomID) {
				t.Fatal("discarded a native room still in progress", err)
			}
		})
	}
}

func TestGuestTrackRecoveryDoesNotPollWhileOtherMediaAdvances(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := Stream{Alive: 1, UID: 900000001, RoomID: "8589934634", RoomKind: RoomHybridMultiGuest, native: &pJoinChannelRes{}}
	queries := 0
	r := &guestRoom{ctx: ctx, source: source, recovery: StreamRecovery{Refresh: func(context.Context) (Stream, error) {
		t.Error("polled playback during healthy reception")
		return source, nil
	}, Room: func(context.Context, Stream) (Stream, error) { queries++; return source, nil }}}
	r.lastMedia.Store(time.Now().UnixNano())
	if _, err := r.refresh(); err != nil || queries != 1 {
		t.Fatal("native-only track recovery failed", err)
	}
}
