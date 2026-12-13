package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"bigo-live-recorder/internal/recording"
	"bigo-live-recorder/internal/state"
	"bigo-live-recorder/internal/timeline"
)

func replayEngine(t *testing.T) (*Engine, state.Broadcast) {
	t.Helper()
	store, log := fixture(t, true, false)
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{store: store, log: log, ctx: ctx, cancel: cancel, replayJobs: make(map[string]bool), replaySlot: make(chan struct{}, 1)}
	t.Cleanup(e.Close)
	b := state.Broadcast{ID: "fixture-room", StreamerID: "test", Directory: t.TempDir(), StartedAt: time.Now().Add(-time.Minute), EndedAt: time.Now(), Files: 1}
	j, err := timeline.Open(b.Directory, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	j.Close()
	if err := store.Update(func(d *state.Data) error {
		d.Broadcasts = []state.Broadcast{b}
		d.Recordings = []state.Recording{{ID: "raw", BroadcastID: b.ID, Path: filepath.Join(b.Directory, "raw.mka"), EndedAt: time.Now()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return e, b
}

type modeChangedRecording struct{ fakeRecording }

func (h *modeChangedRecording) Result() recording.Result {
	return recording.Result{Path: h.File(), EndedAt: time.Now(), RoomModeChanged: true}
}

type endedRoomRecording struct{ fakeRecording }

func (h *endedRoomRecording) Result() recording.Result {
	return recording.Result{Path: h.File(), EndedAt: time.Now(), RoomEnded: true}
}

func TestConfirmedRoomEndAutomaticallyQueuesFinalizedReplay(t *testing.T) {
	e, b := replayEngine(t)
	if err := e.store.Update(func(d *state.Data) error { d.Broadcasts[0].EndedAt = time.Time{}; return nil }); err != nil {
		t.Fatal(err)
	}
	e.replay = func(_ context.Context, snapshot state.Broadcast, _ state.Config, _ func(recording.ReplayProgress)) (string, error) {
		if snapshot.EndedAt.IsZero() {
			t.Error("room end was lost before assembling its replay")
		}
		path := filepath.Join(b.Directory, "replay.mkv")
		return path, os.WriteFile(path, []byte("fixture-replay"), 0644)
	}
	it := &item{row: Row{Streamer: state.Streamer{ID: b.StreamerID}}, handle: &endedRoomRecording{}, broadcastID: b.ID}
	e.completed(it)
	waitFor(t, func() bool { return e.store.Data().Broadcasts[0].ReplayPath != "" })
	if saved := e.store.Data().Broadcasts[0]; saved.EndedAt.IsZero() || saved.ReplayError != "" || saved.ReplayPending {
		t.Fatal("completed room remained captured without its replay", saved)
	}
}

func TestRoomModeChangeAutomaticallyQueuesCapturedReplay(t *testing.T) {
	e, b := replayEngine(t)
	e.store.Update(func(d *state.Data) error { d.Broadcasts[0].EndedAt = time.Time{}; return nil })
	e.replay = func(_ context.Context, _ state.Broadcast, _ state.Config, _ func(recording.ReplayProgress)) (string, error) {
		path := filepath.Join(b.Directory, "replay.mkv")
		return path, os.WriteFile(path, []byte("fixture-replay"), 0644)
	}
	h := &modeChangedRecording{}
	it := &item{row: Row{Streamer: state.Streamer{ID: b.StreamerID}}, handle: h, broadcastID: b.ID}
	e.completed(it)
	waitFor(t, func() bool { return e.store.Data().Broadcasts[0].ReplayPath != "" })
	if !e.store.Data().Broadcasts[0].EndedAt.IsZero() || it.handle != nil {
		t.Fatal("mode change falsely closed the room or kept a stale capture")
	}
}

func TestReplayJobsAreDeduplicatedAndDoNotRestoreClearedHistory(t *testing.T) {
	e, b := replayEngine(t)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	e.replay = func(ctx context.Context, b state.Broadcast, _ state.Config, _ func(recording.ReplayProgress)) (string, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		path := filepath.Join(b.Directory, "replay.mkv")
		return path, os.WriteFile(path, []byte("fixture-replay"), 0644)
	}
	if err := e.QueueReplay(b.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := e.QueueReplay(b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ClearRecordingHistory(); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFor(t, func() bool { return !e.store.Data().Broadcasts[0].ReplayPending })
	if calls.Load() != 1 || len(e.store.Data().Recordings) != 0 {
		t.Fatal("duplicate job or cleared history restored")
	}
	if e.store.Data().Broadcasts[0].ReplayPath == "" {
		t.Fatal("replay path was not preserved")
	}
}

func TestReplayShutdownKeepsPendingJobAndDoesNotWaitForExport(t *testing.T) {
	e, b := replayEngine(t)
	started := make(chan struct{})
	e.replay = func(ctx context.Context, _ state.Broadcast, _ state.Config, _ func(recording.ReplayProgress)) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}
	if err := e.QueueReplay(b.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	closed := make(chan struct{})
	go func() { e.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for replay processing")
	}
	if !e.store.Data().Broadcasts[0].ReplayPending {
		t.Fatal("interrupted job cannot resume on the next launch")
	}
	if progress, _ := e.ReplayProgressSince(0); len(progress) != 0 {
		t.Fatal("interrupted job retained live percentages", progress)
	}
}

func TestReplayProgressIsTransientAndSnapshotsRemainImmutable(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("failure=", fail), func(t *testing.T) {
			e, b := replayEngine(t)
			started, release := make(chan struct{}), make(chan struct{})
			e.replay = func(ctx context.Context, _ state.Broadcast, _ state.Config, report func(recording.ReplayProgress)) (string, error) {
				report(recording.ReplayProgress{Stage: "Rendering", Percent: 42})
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				if fail {
					return "", errors.New("synthetic render failure")
				}
				path := filepath.Join(b.Directory, "replay.mkv")
				return path, os.WriteFile(path, []byte("fixture-replay"), 0644)
			}
			if err := e.QueueReplay(b.ID); err != nil {
				t.Fatal(err)
			}
			<-started
			savedRevision := e.store.DataRevision()
			progress, revision := e.ReplayProgressSince(0)
			if progress[b.ID] != (recording.ReplayProgress{Stage: "Rendering", Percent: 42}) {
				t.Fatal("missing live progress", progress)
			}
			if n := testing.AllocsPerRun(100, func() { e.ReplayProgressSince(revision) }); n != 0 {
				t.Fatal("unchanged progress snapshots allocate", n)
			}
			e.setReplayProgress(b.ID, recording.ReplayProgress{Stage: "Rendering", Percent: 42})
			if e.ReplayProgressRevision() != revision {
				t.Fatal("duplicate percentage invalidated the snapshot")
			}
			e.setReplayProgress(b.ID, recording.ReplayProgress{Stage: "Rendering", Percent: 43})
			next, nextRevision := e.ReplayProgressSince(revision)
			if nextRevision == revision || next[b.ID].Percent != 43 || progress[b.ID].Percent != 42 {
				t.Fatal("live update missed or mutated an earlier snapshot", next, progress)
			}
			if e.store.DataRevision() != savedRevision {
				t.Fatal("percentage changes rewrote recording history")
			}
			close(release)
			waitFor(t, func() bool { return !e.store.Data().Broadcasts[0].ReplayPending })
			waitFor(t, func() bool { p, _ := e.ReplayProgressSince(0); return len(p) == 0 })
			saved := e.store.Data().Broadcasts[0]
			if (saved.ReplayError != "") != fail || (saved.ReplayPath == "") != fail {
				t.Fatal("progress cleanup changed the replay result", saved)
			}
		})
	}
}

func TestReplayCannotStartBeforeFilesFinish(t *testing.T) {
	e, b := replayEngine(t)
	e.replay = func(context.Context, state.Broadcast, state.Config, func(recording.ReplayProgress)) (string, error) {
		t.Error("started replay before recording finalized")
		return "", nil
	}
	e.store.Update(func(d *state.Data) error {
		d.Broadcasts[0].EndedAt = time.Time{}
		d.Recordings[0].EndedAt = time.Time{}
		return nil
	})
	if err := e.QueueReplay(b.ID); err == nil {
		t.Fatal("accepted an active raw recording")
	}
}

func TestReplayOfFinalizedCaptureDoesNotClaimTheRoomEnded(t *testing.T) {
	e, b := replayEngine(t)
	e.store.Update(func(d *state.Data) error { d.Broadcasts[0].EndedAt = time.Time{}; return nil })
	e.replay = func(_ context.Context, snapshot state.Broadcast, _ state.Config, _ func(recording.ReplayProgress)) (string, error) {
		if !snapshot.EndedAt.IsZero() || snapshot.ReplayThrough.IsZero() {
			t.Error("capture snapshot was confused with a confirmed room end")
		}
		path := filepath.Join(b.Directory, "replay.mkv")
		return path, os.WriteFile(path, []byte("fixture-replay"), 0644)
	}
	e.resumeReplays() // Also repairs captures saved before this startup.
	waitFor(t, func() bool { return e.store.Data().Broadcasts[0].ReplayPath != "" })
	saved := e.store.Data().Broadcasts[0]
	if !saved.EndedAt.IsZero() || saved.ReplayThrough.IsZero() {
		t.Fatal("snapshot closed its room or lost its capture boundary", saved)
	}
	entries, err := timeline.Read(b.Directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Kind == "broadcast_end" {
			t.Fatal("wrote a false room-end confirmation")
		}
	}
}

func TestReplayRebuildsWhenAnotherCaptureFinishesDuringProcessing(t *testing.T) {
	e, b := replayEngine(t)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	e.replay = func(ctx context.Context, snapshot state.Broadcast, _ state.Config, _ func(recording.ReplayProgress)) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		path := filepath.Join(b.Directory, "replay.mkv")
		return path, os.WriteFile(path, []byte("fixture-replay"), 0644)
	}
	if err := e.QueueReplay(b.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	next := b.EndedAt.Add(time.Minute)
	e.store.Update(func(d *state.Data) error {
		d.Recordings = append(d.Recordings, state.Recording{ID: "later", BroadcastID: b.ID, Path: filepath.Join(b.Directory, "later.mka"), EndedAt: next})
		return nil
	})
	close(release)
	waitFor(t, func() bool { return e.store.Data().Broadcasts[0].ReplayThrough.Equal(next) })
	if calls.Load() != 2 {
		t.Fatal("new finalized media was not included", calls.Load())
	}
}
