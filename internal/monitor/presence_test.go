package monitor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/bigolistener"
	"bigo-live-recorder/internal/logging"
	"bigo-live-recorder/internal/state"
)

type presenceSourceClient struct {
	sourceClient
	presence func(context.Context, string) (bigo.Stream, error)
}

func (c *presenceSourceClient) Presence(ctx context.Context, id string) (bigo.Stream, error) {
	return c.presence(ctx, id)
}

func webOfflineFixture() bigo.Stream {
	return bigo.Stream{UID: 123, RoomID: "0"}
}

func TestInactiveAccountCheckedAtEveryStartup(t *testing.T) {
	store, log := fixture(t, true, true)
	var calls atomic.Int64
	client := &presenceSourceClient{
		sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) {
			return bigo.Stream{}, nil
		}},
		presence: func(context.Context, string) (bigo.Stream, error) {
			if calls.Add(1) == 1 {
				return bigo.Stream{}, bigo.ErrAccountInactive
			}
			return webOfflineFixture(), nil
		},
	}
	for launch, want := range []string{"Account inactive", "Offline"} {
		e := newEngine(store, log, client, nil)
		e.wakeUp()
		waitFor(t, func() bool { return e.Snapshot().InitialChecks.Completed == 1 })
		e.Close()
		s := e.Snapshot()
		row := s.Rows[0]
		if row.Status != want || row.Error != "" || !row.Startup || calls.Load() != int64(launch+1) {
			t.Fatal("expected one presence check per launch", row, calls.Load())
		}
		if s.Listener.TotalTargets != launch {
			t.Fatal("only a resolved account should count towards subscriptions", s.Listener)
		}
		delay := time.Hour
		if launch == 1 {
			delay = interval(store.Config(), false)
		}
		if got := row.NextCheck.Sub(row.LastCheck); got != delay {
			t.Fatalf("check after %s, want %s", got, delay)
		}
	}
}

func TestInactivePresenceClearsLiveStateAndShortRetries(t *testing.T) {
	for _, tc := range []struct {
		name string
		low  bool
		want time.Duration
	}{
		{"normal", false, time.Hour},
		{"longer low priority interval", true, 2 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, log := fixture(t, false, false)
			cfg := store.Config()
			cfg.ColdSeconds = 7200
			if err := store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if err := store.Update(func(d *state.Data) error {
				d.Streamers[0].RecordingPaused = true
				d.Streamers[0].LowPriority = tc.low
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			client := &presenceSourceClient{presence: func(context.Context, string) (bigo.Stream, error) {
				return bigo.Stream{}, bigo.ErrAccountInactive
			}}
			e := &Engine{ctx: t.Context(), store: store, log: log, client: client, items: make(map[string]*item)}
			e.reconcile()
			it := e.items["test"]
			it.row.Live, it.row.LiveCheckedAt, it.row.RoomKind = true, time.Now(), bigo.RoomAudioMultiGuest
			it.pending, it.retryUntil, it.bootstrapFailures = true, time.Now().Add(time.Minute), 1
			e.check("test")
			e.reconcile()
			if it.row.Status != "Account inactive" || it.row.Error != "" || it.row.Live || !it.row.LiveCheckedAt.IsZero() || it.row.RoomKind != bigo.RoomUnknown {
				t.Fatal("stale live or error state", it.row)
			}
			if !it.initial || it.bootstrapFailures != 0 || it.pending || !it.retryUntil.IsZero() || e.next() != "" || it.row.NextCheck.Sub(it.row.LastCheck) != tc.want {
				t.Fatal("inactive account retained a fast retry", it.row)
			}
			it.row.NextCheck = time.Now().Add(-time.Second)
			if e.next() != "test" {
				t.Fatal("inactive account never became eligible again")
			}
			e.check("test")
			if entries := log.Entries(); len(entries) != 1 || entries[0].Level != "INFO" {
				t.Fatal("repeated inactive checks produced warnings or duplicate logs", entries)
			}
		})
	}
}

func TestInactiveNativeAccountRetriesHourlyUntilUIDResolves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, log := fixture(t, true, false)
		cfg := store.Config()
		cfg.Cookie, cfg.ColdSeconds = "synthetic-cookie", 7200
		if err := store.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(func(d *state.Data) error {
			d.Streamers[0].LowPriority = true
			d.Streamers[0].RecordingPaused = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var result bigo.Stream
		lookupErr := bigo.ErrAccountInactive
		client := &presenceSourceClient{presence: func(context.Context, string) (bigo.Stream, error) {
			return result, lookupErr
		}}
		e := &Engine{ctx: t.Context(), store: store, log: log, client: client, items: make(map[string]*item)}
		e.hub = bigolistener.NewHub(e.ctx, e.messagingSession, nil, nil, nil)
		defer e.hub.Close()
		e.reconcile()
		it := e.items["test"]
		for _, err := range []error{bigo.ErrAccountInactive, context.DeadlineExceeded, bigo.ErrAccountInactive} {
			lookupErr = err
			if e.next() != "test" {
				t.Fatal("missing initial or hourly check")
			}
			e.check("test")
			e.reconcile()
			if it.row.NextCheck.Sub(it.row.LastCheck) != time.Hour || it.subUID != 0 {
				t.Fatal("wrong schedule or premature subscription", it.row)
			}
			time.Sleep(time.Hour - time.Second)
			if e.next() != "" {
				t.Fatal("UID lookup was scheduled too early")
			}
			time.Sleep(time.Second)
		}
		result, lookupErr = webOfflineFixture(), nil
		if e.next() != "test" {
			t.Fatal("UID retry stopped before reactivation")
		}
		e.check("test")
		e.reconcile()
		if store.Data().Streamers[0].UID != 123 || it.subUID != 123 || it.unsubscribe == nil || !it.row.NextCheck.IsZero() {
			t.Fatal("UID was not saved and handed off to native listening", it.row)
		}
		time.Sleep(3 * time.Hour)
		if e.next() != "" {
			t.Fatal("hourly checks continued after subscribing")
		}
	})
}

func TestInactiveScheduleTracksConfirmationForThisUID(t *testing.T) {
	cfg := state.Defaults()
	cfg.Cookie = "synthetic-cookie"
	checked := time.Now().Add(-40 * time.Minute)
	due := checked.Add(time.Hour)
	it := &item{initial: true, inactive: true, row: Row{
		Streamer: state.Streamer{ID: "hidden", UID: 123}, Status: "Account inactive", LastCheck: checked,
	}}
	other := bigolistener.ConnectedStatus(map[uint32]bool{456: true}, 2)
	confirmed := bigolistener.ConnectedStatus(map[uint32]bool{123: true}, 2)
	for _, step := range []struct {
		listener bigolistener.RuntimeStatus
		want     time.Time
	}{
		{other, due},
		{confirmed, time.Time{}},
		{bigolistener.RuntimeStatus{State: "retrying"}, due},
		{confirmed, time.Time{}},
		{other, due},
	} {
		it.syncNativeCheck(cfg, step.listener)
		if !it.row.NextCheck.Equal(step.want) || it.eligible(cfg) != !step.want.IsZero() {
			t.Fatalf("listener %s scheduled %v, want %v", step.listener.State, it.row.NextCheck, step.want)
		}
	}
	it.pending, it.row.NextCheck = true, checked
	it.syncNativeCheck(cfg, confirmed)
	if !it.eligible(cfg) || !it.row.NextCheck.Equal(checked) {
		t.Fatal("confirmation suppressed an incoming signal")
	}
	cfg.PollingBackup = true
	it.pending, it.row.NextCheck = false, due
	it.syncNativeCheck(cfg, confirmed)
	if !it.eligible(cfg) || !it.row.NextCheck.Equal(due) {
		t.Fatal("confirmation suppressed explicit backup polling")
	}
}

func TestInactiveNativeAccountWakesOnTargetedNotification(t *testing.T) {
	t.Run("live alert", func(t *testing.T) {
		testInactiveWake(t, bigolistener.Notification{Attributed: true})
	})
	t.Run("subscription recovery", func(t *testing.T) {
		testInactiveWake(t, bigolistener.Notification{SubscriptionRecovered: true})
	})
}

func testInactiveWake(t *testing.T, notification bigolistener.Notification) {
	store, log := fixture(t, true, false)
	cfg := store.Config()
	cfg.Cookie = "synthetic-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var checks, starts atomic.Int64
	client := &presenceSourceClient{
		sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) {
			if checks.Add(1) == 1 {
				return webOfflineFixture(), nil
			}
			return sourceFixture(), nil
		}},
		presence: func(context.Context, string) (bigo.Stream, error) {
			return bigo.Stream{}, bigo.ErrAccountInactive
		},
	}
	e := newEngine(store, log, client, func(context.Context, state.Streamer, bigo.Stream, state.Config) (activeRecording, error) {
		return testRecording(&starts), nil
	})
	defer e.Close()
	e.wakeUp()
	waitFor(t, func() bool { return e.Snapshot().InitialChecks.Completed == 1 })
	row := e.Snapshot().Rows[0]
	if row.Status != "Account inactive" || row.NextCheck.Sub(row.LastCheck) != time.Hour || e.next() != "" || row.Streamer.UID != 123 {
		t.Fatal("an unconfirmed native subscription needs an hourly check", row)
	}
	deliverNotification(e, bigolistener.Notification{})
	e.mu.Lock()
	it := e.items["test"]
	listening, pending := it.subUID == 123 && it.unsubscribe != nil, it.pending
	e.mu.Unlock()
	if !listening || pending || checks.Load() != 1 {
		t.Fatal("missing subscription or generic notice bypassed the inactive delay")
	}
	deliverNotification(e, notification)
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 })
	if checks.Load() != 2 || starts.Load() != 1 {
		t.Fatal("reactivation did not start exactly one recording")
	}
	deliverNotification(e, bigolistener.Notification{SubscriptionRecovered: true})
	e.mu.Lock()
	defer e.mu.Unlock()
	if !it.recoveryCheck.IsZero() || !it.row.NextCheck.IsZero() {
		t.Fatal("queued a check while already recording")
	}
}

func TestNativePlaybackInfoResolvesAppOnlyBroadcast(t *testing.T) {
	var webCalls, presenceCalls int
	presence := sourceFixture()
	presence.HLS, presence.Avatar = "", "https://images.example/avatar.jpg"
	client := &presenceSourceClient{
		sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) {
			webCalls++
			return webOfflineFixture(), nil
		}},
		presence: func(context.Context, string) (bigo.Stream, error) {
			presenceCalls++
			return presence, nil
		},
	}
	e := &Engine{client: client}
	source, err := e.playbackInfo(context.Background(), state.Streamer{ID: "demo"}, state.Defaults())
	if err != nil || source.Alive != 1 || source.RoomID != presence.RoomID || source.UID != presence.UID || source.Name != presence.Name || source.Avatar != presence.Avatar {
		t.Fatal("web offline status hid the native broadcast", source, err)
	}
	if webCalls != 1 || presenceCalls != 1 || source.URL() != "" {
		t.Fatal("unexpected requests or invented web playback", webCalls, presenceCalls, source)
	}
}

func TestPlaybackInfoPreservesWorkingWebAndOtherMonitoringModes(t *testing.T) {
	for _, test := range []struct {
		name     string
		web      bigo.Stream
		err      error
		native   bool
		quality  string
		override string
	}{
		{name: "working web room", web: sourceFixture(), native: true, quality: "origin"},
		{name: "withheld URL with valid room", web: bigo.Stream{Alive: 1, UID: 123, RoomID: "8589934634"}, err: bigo.ErrURLWithheld, native: true, quality: "origin"},
		{name: "polling only", web: webOfflineFixture(), quality: "origin"},
		{name: "web quality", web: webOfflineFixture(), native: true, quality: "auto"},
		{name: "streamer web override", web: webOfflineFixture(), native: true, quality: "origin", override: "auto"},
		{name: "invalid session", web: webOfflineFixture(), err: bigo.ErrLoginRequired, native: true, quality: "origin"},
		{name: "rate limit", web: webOfflineFixture(), err: &bigo.HTTPError{Status: 429}, native: true, quality: "origin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &presenceSourceClient{
				sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) { return test.web, test.err }},
				presence: func(context.Context, string) (bigo.Stream, error) {
					t.Fatal("unnecessary presence request")
					return bigo.Stream{}, nil
				},
			}
			e := &Engine{client: client}
			cfg := state.Defaults()
			cfg.NativeListening, cfg.StreamQuality = test.native, test.quality
			source, err := e.playbackInfo(context.Background(), state.Streamer{ID: "demo", Quality: test.override}, cfg)
			if !errors.Is(err, test.err) || source.Alive != test.web.Alive || source.RoomID != test.web.RoomID || source.HLS != test.web.HLS {
				t.Fatal("working source or monitoring policy changed", source, err)
			}
		})
	}
}

func TestNativePlaybackInfoRejectsConflictingIdentityAndPresenceErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		uid  uint32
		err  error
	}{
		{name: "different account", uid: 456},
		{name: "presence failure", err: &bigo.HTTPError{Status: 503}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &presenceSourceClient{
				sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) { return webOfflineFixture(), nil }},
				presence: func(context.Context, string) (bigo.Stream, error) {
					return bigo.Stream{UID: test.uid, Alive: 1, RoomID: "8589934634"}, test.err
				},
			}
			e := &Engine{client: client}
			source, err := e.playbackInfo(context.Background(), state.Streamer{ID: "demo"}, state.Defaults())
			if err == nil || source.Alive != 0 || source.RoomID != "0" {
				t.Fatal("failed presence was treated as a usable native room", source, err)
			}
		})
	}
}

func TestNativePlaybackInfoDoesNotOverridePositiveWebPresence(t *testing.T) {
	web := sourceFixture()
	web.RoomID = "0"
	client := &presenceSourceClient{
		sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) { return web, nil }},
		presence:     func(context.Context, string) (bigo.Stream, error) { return bigo.Stream{UID: 123}, nil },
	}
	e := &Engine{client: client}
	source, err := e.playbackInfo(context.Background(), state.Streamer{ID: "demo"}, state.Defaults())
	if err != nil || source.Alive != 1 || source.URL() != web.URL() {
		t.Fatal("negative presence discarded a working web stream", source, err)
	}
}

func TestNativeResumeFromPausedLiveStartsAppOnlyRecording(t *testing.T) {
	store, log := fixture(t, true, false)
	cfg := store.Config()
	cfg.Cookie = "synthetic-cookie"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(data *state.Data) error { data.Streamers[0].RecordingPaused = true; return nil }); err != nil {
		t.Fatal(err)
	}
	var webCalls, presenceCalls, starts atomic.Int64
	presence := sourceFixture()
	presence.HLS = ""
	client := &presenceSourceClient{
		sourceClient: sourceClient{check: func(context.Context, string) (bigo.Stream, error) {
			webCalls.Add(1)
			return webOfflineFixture(), nil
		}},
		presence: func(context.Context, string) (bigo.Stream, error) {
			presenceCalls.Add(1)
			return presence, nil
		},
	}
	e := newEngine(store, log, client, func(_ context.Context, _ state.Streamer, source bigo.Stream, _ state.Config) (activeRecording, error) {
		if source.Alive != 1 || source.RoomID != presence.RoomID || source.UID != presence.UID {
			t.Error("resume lost the app-only room", source)
		}
		return testRecording(&starts), nil
	})
	defer e.Close()
	waitFor(t, func() bool {
		snapshot := e.Snapshot()
		return len(snapshot.Rows) == 1 && snapshot.Rows[0].Status == "Live"
	})
	if e.Snapshot().Recording != 0 || webCalls.Load() != 0 {
		t.Fatal("recording pause resolved playback or started recording")
	}
	if err := e.SetRecordingPaused("test", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.Snapshot().Recording == 1 })
	if starts.Load() != 1 || webCalls.Load() != 1 || presenceCalls.Load() != 2 {
		t.Fatal("resuming native-only monitoring did not resolve one current broadcast", starts.Load(), webCalls.Load(), presenceCalls.Load())
	}
}

func TestNativeRecoveryResolvesAppOnlyRoom(t *testing.T) {
	presence := sourceFixture()
	presence.HLS = ""
	client := &presenceSourceClient{
		sourceClient: sourceClient{
			check: func(context.Context, string) (bigo.Stream, error) { return webOfflineFixture(), nil },
			native: func(_ context.Context, source bigo.Stream) (bigo.Stream, error) {
				if source.Alive != 1 || source.RoomID != presence.RoomID {
					t.Fatal("recovery received the offline web room", source)
				}
				source.HLS, source.Quality = "https://cdn.example/native.m3u8", "native"
				return source, nil
			},
		},
		presence: func(context.Context, string) (bigo.Stream, error) { return presence, nil },
	}
	e := &Engine{client: client, log: &logging.Log{}}
	source, err := e.refreshPlayback(context.Background(), state.Streamer{ID: "demo"}, state.Defaults())
	if err != nil || source.RoomID != presence.RoomID || source.Quality != "native" {
		t.Fatal("recovery ended an app-only broadcast", source, err)
	}
}
