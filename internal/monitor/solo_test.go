package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/bigolistener"
	"bigo-live-recorder/internal/state"
)

type soloFixture struct {
	fakeClient
	confirmedOffline atomic.Bool
	nextRoom         atomic.Bool
	started          chan *fakeRecording
	events           chan bigolistener.Notification
}

func (f *soloFixture) Check(ctx context.Context, id string) (bigo.Stream, error) {
	stream, err := f.fakeClient.Check(ctx, id)
	if f.confirmedOffline.Load() {
		var offline bigo.Stream
		err := json.Unmarshal([]byte(`{"uid":123,"alive":0}`), &offline)
		return offline, err
	}
	stream.RoomID = "101"
	if f.nextRoom.Load() {
		stream.RoomID = "102"
	}
	return stream, err
}

func (f *soloFixture) WatchSoloRoom(ctx context.Context, _ bigo.Stream, _ func(bigo.SoloStatus), _ func(error)) error {
	<-ctx.Done()
	return ctx.Err()
}

func startSoloFixture(t *testing.T, backup bool) (*Engine, *soloFixture, *fakeRecording, *soloWatch) {
	t.Helper()
	store, log := fixture(t, true, backup)
	cfg := store.Config()
	cfg.Cookie = "fixture-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	client := &soloFixture{started: make(chan *fakeRecording, 4), events: make(chan bigolistener.Notification, 1)}
	e := newEngine(store, log, client, func(_ context.Context, _ state.Streamer, s bigo.Stream, _ state.Config) (activeRecording, error) {
		h := &fakeRecording{done: make(chan struct{}), started: time.Now(), name: s.RoomID}
		client.started <- h
		return h, nil
	})
	t.Cleanup(e.Close)
	e.wg.Go(func() { e.listen(e.ctx, "test", client.events) })
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 })
	h := <-client.started
	e.watchSolo(e.ctx, "test", bigo.Stream{RoomID: "101"}, client)
	e.mu.Lock()
	w := e.items["test"].solo
	e.mu.Unlock()
	e.soloEvent("test", w, bigo.SoloAway, nil)
	return e, client, h, w
}

func TestSoloLongAbsenceWaitsForReturnWithoutPolling(t *testing.T) {
	e, f, h, w := startSoloFixture(t, true)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
	e.soloEvent("test", w, bigo.SoloAway, nil)
	e.mu.Lock()
	it := e.items["test"]
	it.row.NextCheck = time.Now().Add(-time.Hour)
	it.retryUntil = it.row.NextCheck
	e.mu.Unlock()
	if e.next() != "" || f.calls.Load() != 1 {
		t.Fatal("polled while away")
	}
	e.soloEvent("test", w, bigo.SoloLive, nil)
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 && f.calls.Load() == 2 })
	e.soloEvent("test", w, bigo.SoloEnded, nil)
	if e.Snapshot().Rows[0].Status != "Recording" {
		t.Fatal("late old-room event affected resumed capture")
	}
}

func TestSoloNewLiveDuringFinalization(t *testing.T) {
	for _, endFirst := range []bool{false, true} {
		e, f, h, w := startSoloFixture(t, false)
		if endFirst {
			e.soloEvent("test", w, bigo.SoloEnded, nil)
		}
		e.mu.Lock()
		e.items["test"].lastAttributed = time.Now()
		e.items["test"].lastSignal = time.Now()
		e.mu.Unlock()
		f.nextRoom.Store(true)
		f.events <- bigolistener.Notification{Attributed: true}
		waitFor(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.items["test"].pending })
		if !endFirst {
			e.soloEvent("test", w, bigo.SoloEnded, nil)
		}
		select {
		case <-h.Done():
			t.Fatal("interrupted old video")
		default:
		}
		if e.next() != "" || f.calls.Load() != 1 {
			t.Fatal("queried active streamer")
		}
		h.Stop()
		e.wakeUp()
		waitFor(t, func() bool { return e.Snapshot().Rows[0].Path == "/test/102.mkv" })
		if f.calls.Load() != 2 {
			t.Fatal("duplicate verification")
		}
	}
}

func TestSoloNewLiveWhileAwayWithoutEnd(t *testing.T) {
	e, f, h, _ := startSoloFixture(t, false)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
	f.events <- bigolistener.Notification{}
	waitFor(t, func() bool { return f.calls.Load() == 2 && e.Snapshot().Rows[0].Status == "Waiting for host" })
	f.nextRoom.Store(true)
	f.events <- bigolistener.Notification{Attributed: true}
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Path == "/test/102.mkv" })
}

func TestSoloInterruptedSubscriptionFallsBack(t *testing.T) {
	e, f, h, w := startSoloFixture(t, false)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
	e.soloEvent("test", w, bigo.SoloLive, errors.New("visitor connection closed"))
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 && f.calls.Load() == 2 })
}

func TestSoloPauseCancelsWait(t *testing.T) {
	e, f, h, w := startSoloFixture(t, false)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
	if err := e.SetMonitoringPaused("test", true); err != nil {
		t.Fatal(err)
	}
	e.soloEvent("test", w, bigo.SoloLive, nil)
	if e.next() != "" || f.calls.Load() != 1 || e.Snapshot().Rows[0].Status != "Monitoring paused" {
		t.Fatal("stale return restarted paused monitor")
	}
}

func TestSoloLiveBeforeOldRoomEndSurvivesStaleCheck(t *testing.T) {
	e, f, h, w := startSoloFixture(t, false)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
	f.events <- bigolistener.Notification{Attributed: true}
	waitFor(t, func() bool { return f.calls.Load() == 2 && e.Snapshot().Rows[0].Status == "Waiting for host" })
	f.nextRoom.Store(true)
	e.soloEvent("test", w, bigo.SoloEnded, nil)
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Path == "/test/102.mkv" })
}

func TestSoloEndWithoutSignalGoesIdle(t *testing.T) {
	for _, backup := range []bool{false, true} {
		e, f, h, w := startSoloFixture(t, backup)
		e.soloEvent("test", w, bigo.SoloEnded, nil)
		h.Stop()
		e.wakeUp()
		waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Offline" })
		if f.calls.Load() != 1 || e.next() != "" {
			t.Fatal("unnecessary check at room end")
		}
		if next := e.Snapshot().Rows[0].NextCheck; backup != next.After(time.Now()) {
			t.Fatalf("incorrect backup schedule: backup=%v next=%v", backup, next)
		}
	}
}

func TestSoloReusedRoomAfterEnd(t *testing.T) {
	for _, mode := range []string{"notification", "backup", "resume"} {
		t.Run(mode, func(t *testing.T) {
			e, f, h, w := startSoloFixture(t, mode == "backup")
			e.soloEvent("test", w, bigo.SoloEnded, nil)
			e.mu.Lock()
			// The last media can keep arriving longer than the stale result window.
			w.endedAt = time.Now().Add(-time.Minute)
			e.mu.Unlock()
			h.Stop()
			e.wakeUp()
			waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Offline" })
			switch mode {
			case "notification":
				f.events <- bigolistener.Notification{Attributed: true}
			case "backup":
				e.mu.Lock()
				e.items["test"].row.NextCheck = time.Now()
				e.mu.Unlock()
				e.wakeUp()
			case "resume":
				if err := e.SetMonitoringPaused("test", true); err != nil {
					t.Fatal(err)
				}
				if err := e.SetMonitoringPaused("test", false); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, func() bool { return e.Snapshot().Rows[0].Path == "/test/101.mkv" })
			if f.calls.Load() != 2 || e.next() != "" {
				t.Fatal("expected a single new check followed by uninterrupted capture")
			}
		})
	}
}

func TestSoloImmediateSameRoomResultGetsOneFreshCheck(t *testing.T) {
	for _, identified := range []bool{false, true} {
		e, f, h, w := startSoloFixture(t, false)
		f.events <- bigolistener.Notification{Attributed: identified}
		waitFor(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return w.signal })
		e.soloEvent("test", w, bigo.SoloEnded, nil)
		if e.next() != "" || f.calls.Load() != 1 {
			t.Fatal("checked while the previous recording was still open")
		}
		h.Stop()
		e.wakeUp()
		waitFor(t, func() bool {
			return f.calls.Load() == 2 && e.Snapshot().Rows[0].Status == "Offline"
		})
		if next := e.Snapshot().Rows[0].NextCheck; !next.Equal(w.endedAt.Add(soloRestartDelay)) || e.next() != "" {
			t.Fatal("stale live result was not deferred until the end of the guard", next)
		}
		var logged bool
		for _, entry := range e.log.Entries() {
			if entry.Streamer == "test" && strings.Contains(entry.Message, "stale playback") {
				logged = true
			}
		}
		if !logged {
			t.Fatal("missing diagnostic for deferred live result")
		}
		e.mu.Lock()
		it := e.items["test"]
		it.sameRoomAfter = time.Now()
		it.row.NextCheck = it.sameRoomAfter
		e.mu.Unlock()
		e.wakeUp()
		waitFor(t, func() bool { return e.Snapshot().Recording == 1 })
		if f.calls.Load() != 3 || e.next() != "" {
			t.Fatal("missed or duplicated the fresh check")
		}
	}
}

func TestSoloConfirmedOfflineAllowsImmediateRoomReuse(t *testing.T) {
	e, f, h, w := startSoloFixture(t, true)
	e.soloEvent("test", w, bigo.SoloEnded, nil)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Offline" })
	f.confirmedOffline.Store(true)
	e.mu.Lock()
	e.items["test"].row.NextCheck = time.Now()
	e.mu.Unlock()
	e.wakeUp()
	waitFor(t, func() bool { return f.calls.Load() == 2 && e.Snapshot().Rows[0].Status == "Offline" })
	f.confirmedOffline.Store(false)
	f.events <- bigolistener.Notification{Attributed: true}
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 })
	if f.calls.Load() != 3 {
		t.Fatal("unexpected checks after an explicit offline result")
	}
}

func TestSoloIdentifiedRestartWithDelayedDirectoryAndMissingEnd(t *testing.T) {
	e, f, h, _ := startSoloFixture(t, false)
	h.Stop()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
	f.events <- bigolistener.Notification{Attributed: true}
	waitFor(t, func() bool { return f.calls.Load() == 2 && e.Snapshot().Rows[0].Status == "Waiting for host" })
	e.mu.Lock()
	it := e.items["test"]
	if !it.pending || it.row.NextCheck.IsZero() || it.retryUntil.IsZero() {
		e.mu.Unlock()
		t.Fatal("stale playback lookup consumed the new-live notification")
	}
	f.nextRoom.Store(true)
	it.row.NextCheck = time.Now()
	e.mu.Unlock()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().Rows[0].Path == "/test/102.mkv" })
}

func TestSoloOpenFileWait(t *testing.T) {
	for _, outcome := range []string{"return", "end", "new live", "disconnect", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			e, f, h, w := startSoloFixture(t, true)
			e.mu.Lock()
			it := e.items["test"]
			e.mu.Unlock()
			ctx, cancel := context.WithCancel(e.ctx)
			defer cancel()
			result := make(chan bigo.SoloStatus, 1)
			go func() { result <- e.waitForHost(ctx, it, w) }()
			waitFor(t, func() bool { return e.Snapshot().Rows[0].Status == "Waiting for host" })
			e.soloEvent("test", w, bigo.SoloAway, nil)
			if s := e.Snapshot(); s.Recording != 1 || s.Rows[0].Path != h.File() || e.next() != "" || f.calls.Load() != 1 {
				t.Fatal("lost active file or checked playback while waiting")
			}
			want := bigo.SoloLive
			switch outcome {
			case "return":
				e.soloEvent("test", w, bigo.SoloLive, nil)
			case "end":
				e.soloEvent("test", w, bigo.SoloEnded, nil)
				want = bigo.SoloEnded
			case "new live":
				f.events <- bigolistener.Notification{}
				waitFor(t, func() bool { return f.calls.Load() == 2 })
				f.nextRoom.Store(true)
				f.events <- bigolistener.Notification{Attributed: true}
				want = bigo.SoloEnded
			case "disconnect":
				e.soloEvent("test", w, bigo.SoloLive, errors.New("connection lost"))
			case "cancel":
				cancel()
				want = bigo.SoloEnded
			}
			select {
			case got := <-result:
				if got != want {
					t.Fatalf("got %v, want %v", got, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("capture did not wake")
			}
			if outcome == "new live" {
				h.Stop()
				e.wakeUp()
				waitFor(t, func() bool { return e.Snapshot().Rows[0].Path == "/test/102.mkv" })
			} else if outcome == "return" && (e.Snapshot().Rows[0].Path != h.File() || f.calls.Load() != 1) {
				t.Fatal("host return restarted monitor")
			}
		})
	}
}
