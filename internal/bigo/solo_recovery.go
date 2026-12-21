package bigo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bigo-live-recorder/internal/fault"
)

// ReopenSolo replaces a failed writer's media session. The monitor still owns
// the subscription, so a return can wake this capture even with a busy queue.
func (r StreamRecovery) ReopenSolo(ctx context.Context, source Stream, solo SoloSubscription, split time.Duration) (Capture, error) {
	if r.Room == nil || solo.Wait == nil || solo.Status == nil || source.RoomID == "" || source.RoomID == "0" || source.RoomKind.MultiGuest() {
		return nil, ErrOriginUnavailable
	}
	r.Log("WARN", "Origin writer stopped while the host was away. Keeping the room subscription for a new file.", "", nil)
	// Reuse the visitor across files. A second join could miss an intervening end.
	r.WatchSolo = func(context.Context, Stream) SoloSubscription { return solo }
	var last error
	for attempt := 1; attempt <= nativeRecoveryAttempts; attempt++ {
		if attempt > 1 {
			if err := waitHLS(ctx, nativeRecoveryDelay); err != nil {
				return nil, err
			}
		}
		if solo.Wait(ctx) != SoloLive || ctx.Err() != nil {
			return nil, ErrRoomEnded
		}
		started := time.Now()
		r.Log("INFO", fmt.Sprintf("Opening a new Origin file directly in the known room (attempt %d of %d).", attempt, nativeRecoveryAttempts), solo.returnDelay(), nil)
		roomCtx, cancel := context.WithTimeout(ctx, nativeRoomRefreshTimeout)
		fresh, err := r.Room(roomCtx, source)
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrRoomEnded) || solo.Status() == SoloEnded || err == nil && fresh.Alive != 1 {
			r.Log("INFO", "Origin recovery stopped because the room ended.", "", nil)
			return nil, ErrRoomEnded
		}
		if err == nil && (fresh.RoomID != source.RoomID || fresh.UID != 0 && source.UID != 0 && fresh.UID != source.UID || fresh.RoomKind.MultiGuest()) {
			r.Log("INFO", "Origin recovery found a different room, host or room mode. Returning to monitoring.", "", nil)
			return nil, ErrRoomModeChanged
		}
		if err == nil && solo.Status() == SoloAway {
			attempt = 0
			continue
		}
		if err == nil {
			var capture *nativeCapture
			capture, err = newNativeCapture(ctx, fresh, r)
			if err == nil {
				capture.splitInterval = split
				r.Log("INFO", "Origin reconnected to the same room after the writer stopped.", fmt.Sprintf("Media setup and room lookup took %s.", time.Since(started).Round(time.Millisecond)), nil)
				return capture, nil
			}
		}
		last = err
		r.Log("WARN", "Could not reopen Origin in the known room: "+fault.Reason(err), fmt.Sprintf("Attempt %d took %s.", attempt, time.Since(started).Round(time.Millisecond)), err)
		if fault.RequiresAction(err) {
			break
		}
	}
	return nil, last
}
