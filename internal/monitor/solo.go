package monitor

import (
	"context"
	"errors"
	"time"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/network"
	"bigo-live-recorder/internal/state"
)

type soloRoomClient interface {
	WatchSoloRoom(context.Context, bigo.Stream, func(bigo.SoloStatus), func(error)) error
}

// Allow one normal restart retry interval for stale directory results.
const soloRestartDelay = 15 * time.Second

// A subscription belongs to a broadcast, not an output file. All fields are
// protected by Engine.mu. Pointer identity rejects late callbacks after reuse.
type soloWatch struct {
	room       string
	status     bigo.SoloStatus
	returned   bool
	returnedAt time.Time
	endedAt    time.Time
	identified bool
	signal     bool // A new-live notification may precede the old room end.
	gap        bool // A visitor disconnect may have hidden a return notice.
	cancel     context.CancelFunc
	changed    chan struct{}
	verify     bool // One new-live signal to resolve if media is suspended.
}

func (w *soloWatch) wake() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (it *item) stopSolo() {
	if it.solo != nil {
		it.solo.cancel()
		it.solo.wake()
		it.solo = nil
	}
}

func (e *Engine) watchSolo(recordCtx context.Context, id string, source bigo.Stream, client soloRoomClient) bigo.SoloSubscription {
	e.mu.Lock()
	defer e.mu.Unlock()
	it := e.items[id]
	if it == nil || recordCtx.Err() != nil || e.ctx.Err() != nil || source.RoomID == "" || source.RoomID == "0" || source.RoomKind.MultiGuest() || it.row.Streamer.Paused || it.row.Streamer.RecordingPaused {
		return bigo.SoloSubscription{}
	}
	it.stopSolo()
	ctx, cancel := context.WithCancel(network.WithRoute(e.ctx, network.FromContext(recordCtx)))
	w := &soloWatch{room: source.RoomID, cancel: cancel, changed: make(chan struct{}, 1)}
	it.solo = w
	e.wg.Go(func() {
		err := client.WatchSoloRoom(ctx, source, func(status bigo.SoloStatus) {
			e.soloEvent(id, w, status, nil)
		}, func(err error) {
			e.soloEvent(id, w, bigo.SoloLive, err)
		})
		if errors.Is(err, bigo.ErrRoomEnded) {
			e.soloEvent(id, w, bigo.SoloEnded, nil)
		} else if ctx.Err() == nil {
			e.soloEvent(id, w, bigo.SoloLive, err)
		}
	})
	return bigo.SoloSubscription{Status: func() bigo.SoloStatus {
		e.mu.Lock()
		defer e.mu.Unlock()
		if it.solo != w || w.gap {
			return bigo.SoloLive
		}
		return w.status
	},
		ReturnedAt: func() time.Time {
			e.mu.Lock()
			defer e.mu.Unlock()
			return w.returnedAt
		},
		Wait: func(ctx context.Context) bigo.SoloStatus {
			return e.waitForHost(ctx, it, w)
		}}
}

// The recording handle stays attached, so the regular check queue cannot poll
// this streamer. Only a new-live notification warrants resolving another room.
func (e *Engine) waitForHost(ctx context.Context, it *item, w *soloWatch) bigo.SoloStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	if it.row.Status == "Recording" {
		it.row.Status = "Waiting for host"
		defer func() {
			if it.handle != nil && it.row.Status == "Waiting for host" {
				it.row.Status = "Recording"
			}
		}()
	}
	for it.solo == w && ctx.Err() == nil {
		if w.gap {
			return bigo.SoloLive
		}
		if w.status != bigo.SoloAway {
			return w.status
		}
		if w.verify {
			w.verify = false
			target := it.row.Streamer
			e.mu.Unlock()
			stream, err := e.playbackInfo(ctx, target, e.store.Config())
			e.mu.Lock()
			if it.solo == w && ctx.Err() == nil && (err == nil || errors.Is(err, bigo.ErrURLWithheld)) &&
				stream.Alive == 1 && stream.RoomID != "" && stream.RoomID != "0" && stream.RoomID != w.room {
				// Leave the notification queued for the normal start path after EOF.
				return bigo.SoloEnded
			}
			continue
		}
		e.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-w.changed:
		}
		e.mu.Lock()
	}
	if ctx.Err() != nil {
		return bigo.SoloEnded
	}
	return bigo.SoloLive
}

func (e *Engine) soloEvent(id string, w *soloWatch, status bigo.SoloStatus, gap error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it := e.items[id]
	if it == nil || it.solo != w || w.status == bigo.SoloEnded || e.ctx.Err() != nil {
		return
	}
	if gap != nil {
		if w.gap {
			return
		}
		e.log.WriteError("WARN", id, "Solo room events interrupted. Using normal media recovery while reconnecting.", gap)
		if w.status != bigo.SoloAway {
			return
		}
		w.gap = true
		w.wake()
		if it.handle == nil && it.recordCancel == nil {
			it.finishSolo()
			e.wakeUp()
		}
		return
	}
	w.gap = false
	if status == w.status {
		return
	}
	w.status = status
	w.wake()
	switch status {
	case bigo.SoloAway:
		w.returnedAt = time.Time{}
		e.log.Write("INFO", id, "Host away. Keeping incoming media and watching for the host to return.")
		return
	case bigo.SoloEnded:
		w.endedAt = time.Now()
		e.log.Write("INFO", id, "Solo room ended. Keeping any remaining media until the stream stops.")
		it.lastSignal, it.lastAttributed = time.Time{}, time.Time{}
	case bigo.SoloLive:
		it.lastSignal, it.lastAttributed = time.Time{}, time.Time{}
		w.returned = true
		w.returnedAt = time.Now()
		e.log.Write("INFO", id, "Host returned to the solo room.")
	}
	// Never interrupt or check a working capture. completed consumes the latest
	// state, including events that arrived while FFmpeg was finalizing.
	if it.handle == nil && it.recordCancel == nil {
		// The file may already have closed while waiting for the host.
		if status == bigo.SoloEnded && it.config.SplitEnabled() {
			e.persistHistory(func(d *state.Data) {
				if b := latestSplit(d.Broadcasts, id, w.room); b != nil {
					b.RoomEnded = true
				}
			})
		}
		if status == bigo.SoloLive {
			e.log.Write("INFO", id, "No open Origin capture at host return. Queuing a playback check.")
		}
		it.finishSolo()
		e.wakeUp()
	}
}

// finishSolo handles the gap between files. A live signal queued during the
// old recording always gets a chance to resolve the current broadcast.
func (it *item) finishSolo() {
	w := it.solo
	if w == nil {
		return
	}
	it.row.NextCheck = time.Now()
	it.row.Status = "Waiting"
	it.initial = false
	if w.status == bigo.SoloAway {
		if w.gap {
			return
		}
		it.initial = true
		it.row.Status = "Waiting for host"
		if !it.pending {
			it.row.NextCheck = time.Time{}
		}
		return
	}
	if w.status == bigo.SoloLive && !w.returnedAt.IsZero() {
		it.returnRoom = w.room
		it.returnTime = w.returnedAt
	}
	it.stopSolo()
	if w.status == bigo.SoloEnded {
		it.endedRoom = w.room
		// Time spent receiving the last media already counts toward this delay.
		it.sameRoomAfter = w.endedAt.Add(soloRestartDelay)
		if w.signal {
			it.pending = true
			it.identifiedSignal = w.identified
			it.retryUntil = time.Now().Add(2 * time.Minute)
		}
		it.initial = true
		it.row.Live = false
		it.row.Status = "Offline"
		it.row.LiveCheckedAt = time.Now()
		if !it.pending {
			// A zero time is immediately eligible with backup polling enabled.
			// Native-only reconciliation clears this schedule.
			it.row.NextCheck = time.Now().Add(interval(it.config, it.row.Streamer.LowPriority))
		}
	}
}

// resolveSolo runs only between recordings. A live signal can arrive before
// the old room closes or before the new room appears in playback results.
func (e *Engine) resolveSolo(it *item, stream bigo.Stream, signalAtStart uint64, checkStarted time.Time) bool {
	if w := it.solo; w != nil && w.status == bigo.SoloAway {
		if stream.Alive == 1 && stream.RoomID != "" && stream.RoomID != w.room {
			it.stopSolo()
			return false
		}
		if w.gap {
			return false
		}
		it.row.Live = true
		it.finishSolo()
		it.resolveRestart(signalAtStart)
		return true
	}
	if it.endedRoom == "" {
		return false
	}
	if stream.Alive == 1 {
		if stream.RoomID != it.endedRoom || !checkStarted.Before(it.sameRoomAfter) {
			if stream.RoomID == it.endedRoom {
				e.log.Write("INFO", it.row.Streamer.ID, "BIGO reports the previous solo room live again. Accepting the reused room ID.")
			}
			it.endedRoom, it.sameRoomAfter = "", time.Time{}
			return false
		}
		// Even a generic notification may be the only signal for a quick
		// restart. Recheck once at the original deadline, never extend it.
		it.pending = true
		it.row.NextCheck = it.sameRoomAfter
		if it.signalVersion != signalAtStart {
			it.row.NextCheck = time.Now()
		}
		e.log.Write("INFO", it.row.Streamer.ID, "Live result matches a solo room that just ended. Queued a fresh check to rule out stale playback.")
	} else {
		// An explicit offline result separates broadcasts. Keep any bounded
		// notification retries while waiting for the new live to appear.
		if stream.Offline() {
			it.sameRoomAfter = time.Time{}
		}
		it.resolveRestart(signalAtStart)
	}
	it.row.Live = false
	it.row.Status = "Offline"
	return true
}

func (it *item) resolveRestart(signalAtStart uint64) {
	// Generic wakeups can target unrelated accounts. Only retry an identified
	// restart if the directory still serves the old room or reports offline.
	if it.signalVersion != signalAtStart {
		it.row.NextCheck = time.Now()
	} else if it.pending && it.identifiedSignal && time.Now().Before(it.retryUntil) {
		it.row.NextCheck = time.Now().Add(soloRestartDelay)
	} else {
		it.pending = false
		it.retryUntil = time.Time{}
		if it.solo != nil {
			it.row.NextCheck = time.Time{}
		}
	}
}
