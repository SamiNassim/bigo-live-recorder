package monitor

import (
	"context"
	"testing"
	"time"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/bigolistener"
	"bigo-live-recorder/internal/state"
)

func TestIdentifiedAlertBypassesEarlierGenericCooldown(t *testing.T) {
	store, log := fixture(t, true, false)
	cfg := store.Config()
	cfg.Cookie = "fixture-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	client := &fakeClient{offline: true}
	e := newEngine(store, log, client, nil)
	defer e.Close()
	waitFor(t, func() bool { return client.calls.Load() == 1 && e.Snapshot().Rows[0].Status == "Offline" })
	events := make(chan bigolistener.Notification, 1)
	go e.listen(e.ctx, "test", events)
	events <- bigolistener.Notification{}
	waitFor(t, func() bool { return client.calls.Load() == 2 && e.Snapshot().Rows[0].Status == "Offline" })
	events <- bigolistener.Notification{Attributed: true}
	waitFor(t, func() bool { return client.calls.Load() == 3 && e.Snapshot().Rows[0].Status == "Offline" })
	for range 5 {
		events <- bigolistener.Notification{Attributed: true}
	}
	time.Sleep(80 * time.Millisecond)
	if client.calls.Load() != 3 {
		t.Fatal("duplicate identified alerts bypassed their own cooldown", client.calls.Load())
	}
}

type interruptedCheckClient struct {
	fakeClient
	checking chan struct{}
	finish   chan struct{}
	checkErr error
}

func (c *interruptedCheckClient) Check(ctx context.Context, _ string) (bigo.Stream, error) {
	switch c.calls.Add(1) {
	case 1:
		return bigo.Stream{UID: 123}, nil
	case 2:
		close(c.checking)
		select {
		case <-c.finish:
			return bigo.Stream{UID: 123}, c.checkErr
		case <-ctx.Done():
			return bigo.Stream{}, ctx.Err()
		}
	default:
		return bigo.Stream{UID: 123, Alive: 1, RoomID: "fixture-room", HLS: "https://example.test/live.m3u8"}, nil
	}
}

func deliverNotification(e *Engine, n bigolistener.Notification) {
	ch := make(chan bigolistener.Notification, 1)
	ch <- n
	close(ch)
	e.listen(e.ctx, "test", ch)
}

func TestSubscriptionRecoveryChecksOnceWithoutAffectingLiveAlerts(t *testing.T) {
	store, log := fixture(t, true, false)
	cfg := store.Config()
	cfg.Cookie = "synthetic-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	client := &fakeClient{offline: true}
	e := &Engine{ctx: t.Context(), store: store, log: log, client: client, items: make(map[string]*item)}
	e.reconcile()
	e.check("test")
	e.reconcile()
	it := e.items["test"]
	deliverNotification(e, bigolistener.Notification{SubscriptionRecovered: true})
	e.reconcile()
	if e.next() != "test" || it.pending || !it.retryUntil.IsZero() || !it.lastSignal.IsZero() {
		t.Fatal("expected a single check independent of live alert retries and cooldowns")
	}
	e.check("test")
	e.reconcile()
	if client.calls.Load() != 2 || it.row.Status != "Offline" || e.next() != "" || !it.row.NextCheck.IsZero() {
		t.Fatal("recovery left an offline streamer polling", it.row)
	}
	deliverNotification(e, bigolistener.Notification{Attributed: true})
	if e.next() != "test" || !it.pending {
		t.Fatal("recovery suppressed a subsequent live alert")
	}
}

func TestSubscriptionRecoveryRespectsPauses(t *testing.T) {
	store, log := fixture(t, true, false)
	cfg := store.Config()
	cfg.Cookie = "synthetic-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	client := &fakeClient{offline: true}
	e := &Engine{ctx: t.Context(), store: store, log: log, client: client, items: make(map[string]*item)}
	e.reconcile()
	it := e.items["test"]
	recovered := bigolistener.Notification{SubscriptionRecovered: true}
	if err := e.SetRecordingPaused("test", true); err != nil {
		t.Fatal(err)
	}
	e.check("test")
	e.reconcile()
	client.offline = false
	deliverNotification(e, recovered)
	if e.next() != "test" {
		t.Fatal("paused recording should still check presence")
	}
	e.check("test")
	if client.presenceCalls.Load() != 2 || client.calls.Load() != 0 || it.row.Status != "Live" || e.next() != "" {
		t.Fatal("expected a presence-only check", it.row)
	}
	if err := e.SetMonitoringPaused("test", true); err != nil {
		t.Fatal(err)
	}
	deliverNotification(e, recovered)
	if !it.recoveryCheck.IsZero() {
		t.Fatal("queued a check while monitoring was paused")
	}
}

func TestNotificationDuringFallbackCheckIsNotClearedByOldResponse(t *testing.T) {
	for name, n := range map[string]bigolistener.Notification{
		"identified": {Attributed: true},
		"recovered":  {SubscriptionRecovered: true},
	} {
		t.Run(name+"/offline", func(t *testing.T) { testAlertDuringCheck(t, n, nil) })
		t.Run(name+"/inactive", func(t *testing.T) { testAlertDuringCheck(t, n, bigo.ErrAccountInactive) })
	}
}

func testAlertDuringCheck(t *testing.T, n bigolistener.Notification, checkErr error) {
	store, log := fixture(t, true, false)
	cfg := store.Config()
	cfg.Cookie = "fixture-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	client := &interruptedCheckClient{checking: make(chan struct{}), finish: make(chan struct{}), checkErr: checkErr}
	e := newEngine(store, log, client, func(context.Context, state.Streamer, bigo.Stream, state.Config) (activeRecording, error) {
		return &fakeRecording{done: make(chan struct{}), started: time.Now()}, nil
	})
	defer e.Close()
	waitFor(t, func() bool { return client.calls.Load() == 1 && e.Snapshot().Rows[0].Status == "Offline" })
	events := make(chan bigolistener.Notification, 1)
	go e.listen(e.ctx, "test", events)
	events <- bigolistener.Notification{}
	select {
	case <-client.checking:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback check did not start")
	}
	e.mu.Lock()
	previousSignalTime := e.items["test"].lastSignal
	e.mu.Unlock()
	events <- n
	waitFor(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		if n.SubscriptionRecovered {
			return !e.items["test"].recoveryCheck.IsZero()
		}
		return !e.items["test"].lastAttributed.IsZero()
	})
	// Windows can deliver both accepted signals in one clock tick. Force that
	// case on every platform so timestamp precision cannot hide a lost alert.
	e.mu.Lock()
	e.items["test"].lastSignal = previousSignalTime
	e.mu.Unlock()
	close(client.finish)
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 })
	if client.calls.Load() != 3 {
		t.Fatal("new notification did not resolve playback exactly once", client.calls.Load())
	}
}
