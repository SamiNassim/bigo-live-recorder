package bigo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bigo-live-recorder/internal/fault"
)

const nativeAudioRecoveryTimeout = 6 * time.Second
const nativeAudioRecoveryVideoAge = 2 * time.Second
const nativeAudioRecoveryMaxLagMS = 1000
const nativeAudioRecoveryMaxLeadMS = 5000

func audioTrackFailed(err error) bool {
	var failed *nativeTrackFailure
	return errors.As(err, &failed) && failed.conn != nil && !failed.conn.video
}

func (s *nativeMediaSession) canRecoverAudio(err error) bool {
	var failed *nativeTrackFailure
	if s.video == nil || !errors.As(err, &failed) || failed.conn == nil || failed.conn.video {
		return false
	}
	return s.videoRecentlyPlayable(failed.at)
}

func (s *nativeMediaSession) videoRecentlyPlayable(at time.Time) bool {
	elapsed := s.video.lastPlayable.Load()
	return elapsed > 0 && at.Sub(s.video.setupStarted.Add(time.Duration(elapsed-1))) <= nativeAudioRecoveryVideoAge
}

// A returning track may begin with cached samples from a previous connection.
func (o *nativeMediaOrder) alignedAudio(f nativeMediaFrame) bool {
	delta := int32(f.pts - o.videoPTS)
	stamp := int64(int32(f.pts-o.base)) * 90
	return delta >= -nativeAudioRecoveryMaxLagMS && delta <= nativeAudioRecoveryMaxLeadMS &&
		stamp >= 0 && (o.audioTime.IsZero() || stamp > o.audioPTS) && o.acceptsAudio(stamp, time.Unix(0, f.received))
}

// Keep the video socket and clock while the audio track is unavailable.
// Allow one same-room refresh per interruption. A short-lived replacement
// delays the first attempt but still needs a way to replace a stale route.
func (c *nativeCapture) recoverAudio(source *Stream, session *nativeMediaSession, order *nativeMediaOrder, cause error) error {
	started := time.Now()
	if err := c.drainNativeMedia(session, order, true); err != nil {
		return err
	}
	var failed *nativeTrackFailure
	rapid := session.audioRetried && errors.As(cause, &failed) && failed.at.Sub(failed.conn.setupStarted) < 2*nativeAudioRecoveryTimeout
	session.audioRetried = true
	allowRefresh := c.recovery.Room != nil && source.RoomID != "" && source.RoomID != "0"
	tryRoute := func() error {
		err := c.tryAudio(source, session, order, started, false)
		if !allowRefresh || !c.retryAudio(session, err) {
			return err
		}
		allowRefresh = false
		c.recovery.Log("WARN", "Origin audio retry failed. Refreshing the room.", "Video remains open while obtaining a fresh native audio route.", err)
		return c.tryAudio(source, session, order, started, true)
	}
	err := cause
	if !rapid {
		c.recovery.Log("WARN", "Origin audio interrupted. Keeping video open.", "Trying the current room's audio route while continuing to record video.", cause)
		err = tryRoute()
	}
	if !c.retryAudio(session, err) {
		return err
	}
	c.recovery.Log("WARN", "Origin audio is unavailable. Continuing to record video and retrying audio.", "", err)
	for delay := 10 * time.Second; ; delay = min(time.Minute, 2*delay) {
		if waitErr := c.waitAudioRetry(session, order, delay); waitErr != nil {
			return waitErr
		}
		if !c.retryAudio(session, err) {
			return err
		}
		err = tryRoute()
		if !c.retryAudio(session, err) {
			return err
		}
	}
}

func (c *nativeCapture) retryAudio(session *nativeMediaSession, err error) bool {
	if err == nil || session.ctx.Err() != nil || c.soloState() != SoloLive || !session.videoRecentlyPlayable(time.Now()) ||
		fault.RequiresAction(err) || errors.Is(err, errNativeMediaOrderClock) || errors.Is(err, ErrRoomEnded) || errors.Is(err, ErrRoomModeChanged) {
		return false
	}
	var failed *nativeTrackFailure
	return !errors.As(err, &failed) || failed.conn != nil && !failed.conn.video
}

func (c *nativeCapture) waitAudioRetry(session *nativeMediaSession, order *nativeMediaOrder, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-session.ctx.Done():
			return session.ctx.Err()
		case <-timer.C:
			return nil
		case err := <-session.failed:
			if !audioTrackFailed(err) {
				return err
			}
		case f := <-session.events:
			if f.video {
				if err := order.add(f, c.queue.push); err != nil {
					return err
				}
			}
		}
	}
}

func (c *nativeCapture) tryAudio(current *Stream, session *nativeMediaSession, order *nativeMediaOrder, started time.Time, refresh bool) error {
	source := *current
	attemptStarted := time.Now()
	ctx, cancel := context.WithTimeout(session.ctx, nativeAudioRecoveryTimeout)
	defer cancel()
	type result struct {
		conn    *nativeMediaConn
		source  Stream
		refresh time.Duration
		err     error
	}
	ready := make(chan result)
	go func() {
		opened := result{source: source}
		if refresh {
			roomCtx, stop := context.WithTimeout(ctx, nativeRoomRefreshTimeout)
			opened.source, opened.err = c.recovery.Room(roomCtx, source)
			stop()
			opened.refresh = time.Since(attemptStarted)
			if opened.err == nil {
				fresh := opened.source
				if fresh.Alive != 1 || fresh.RoomID != source.RoomID || fresh.RoomKind != source.RoomKind ||
					(fresh.UID != 0 && source.UID != 0 && fresh.UID != source.UID) {
					opened.err = ErrRoomModeChanged
				} else if fresh.native == nil || len(fresh.native.media) == 0 || len(fresh.native.cookie) == 0 {
					opened.err = ErrOriginUnavailable
				}
			}
			if opened.err != nil {
				opened.err = fault.Wrap("could not refresh the Origin audio route", opened.err)
			}
		}
		if opened.err == nil {
			channel := opened.source.native
			opened.conn, opened.err = dialNativeMedia(ctx, channel.media, channel.source, channel.sid, false)
			if opened.err == nil {
				stop := context.AfterFunc(ctx, func() { opened.conn.Close() })
				opened.err = opened.conn.login(channel, opened.source.UID)
				stop()
			}
			if opened.err != nil {
				opened.err = fault.Wrap("could not reopen the Origin audio socket", opened.err)
			}
		}
		select {
		case ready <- opened:
		case <-ctx.Done():
			if opened.conn != nil {
				opened.conn.Close()
			}
		}
	}()
	var connected time.Time
	var refreshTime time.Duration
	var replacement *nativeMediaConn
	var stopTrack func()
	defer func() {
		if stopTrack != nil {
			stopTrack()
		} else if replacement != nil {
			replacement.Close()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return fault.Wrap("audio-only recovery did not restore synchronized audio", ctx.Err())
		case err := <-session.failed:
			var failed *nativeTrackFailure
			if errors.As(err, &failed) && failed.conn != nil && !failed.conn.video && failed.conn != replacement {
				continue // This receiver was stopped before this attempt.
			}
			return err
		case opened := <-ready:
			replacement = opened.conn
			if opened.err != nil {
				return opened.err
			}
			if refresh && !session.videoRecentlyPlayable(time.Now()) {
				return errors.New("video stopped arriving during the native audio refresh")
			}
			// A failed replacement may have queued stale samples.
			if err := c.drainNativeMedia(session, order, false); err != nil {
				return err
			}
			*current, refreshTime = opened.source, opened.refresh
			connected = time.Now()
			replacement.report = c.recovery.Report
			replacement.setupStarted = connected
			if stopTrack = session.startTrack(replacement, current.native); stopTrack == nil {
				return context.Canceled
			}
		case frame := <-session.events:
			if !connected.IsZero() && !frame.video {
				if !order.alignedAudio(frame) {
					continue // Cached or out-of-epoch audio.
				}
				if err := order.add(frame, c.queue.push); err != nil {
					return err
				}
				details := fmt.Sprintf("Audio-only recovery took %s. Audio socket setup took %s. First aligned audio PTS minus video PTS: %d ms.",
					time.Since(started).Round(time.Millisecond), (connected.Sub(attemptStarted) - refreshTime).Round(time.Millisecond), int32(frame.pts-order.videoPTS))
				if refresh {
					details += fmt.Sprintf(" Native room refresh took %s.", refreshTime.Round(time.Millisecond))
				}
				c.recovery.Log("INFO", "Origin audio resumed",
					details, nil)
				replacement, stopTrack = nil, nil
				return nil
			}
			if !frame.video {
				continue
			}
			if err := order.add(frame, c.queue.push); err != nil {
				return err
			}
		}
	}
}
