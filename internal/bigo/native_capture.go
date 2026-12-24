package bigo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"bigo-live-recorder/internal/fault"
)

const nativeRecoveryAttempts = 3
const nativeRecoveryDelay = 5 * time.Second
const nativeRoomRefreshTimeout = 3 * time.Second

type nativeCapture struct {
	ctx               context.Context
	cancel            context.CancelFunc
	queue             *nativeFrameQueue
	done              chan struct{}
	recovery          StreamRecovery
	mu                sync.Mutex
	nextMu            sync.Mutex
	session           *nativeMediaSession
	startVideoOnly    bool
	solo              SoloSubscription
	reconnectErr      error
	partDone          <-chan struct{}
	deferred          []*nativeFrameQueue
	reason            string
	clock             *nativeTSClock
	gops              []nativeVideoGOP
	openFallback      func(context.Context, Stream) (Capture, error)
	replacement       Capture
	replacementReason bool
	guest             bool
	epoch             time.Time
	timing            *CaptureTiming
	videoHeaders      nativeVideoHeaders
	splitInterval     time.Duration
}

type nativeVideoGOP struct {
	pts    uint32
	frames *nativeFrameQueue
}

func newNativeCapture(parent context.Context, source Stream, recovery StreamRecovery) (*nativeCapture, error) {
	return newNativeCaptureWithFallback(parent, source, recovery, nil)
}

func newNativeCaptureWithFallback(parent context.Context, source Stream, recovery StreamRecovery, openFallback func(context.Context, Stream) (Capture, error)) (*nativeCapture, error) {
	ctx, cancel := context.WithCancel(parent)
	// Keep the web fallback (and upgrades from it) waiting for both tracks.
	// App-only rooms may have no alternative to an otherwise healthy video.
	session, err := openNativeMediaSession(ctx, source, recovery.Report, source.URL() == "")
	if err != nil {
		cancel()
		return nil, err
	}
	c := &nativeCapture{ctx: ctx, cancel: cancel, queue: newNativeFrameQueue(8 << 20), done: make(chan struct{}), recovery: recovery, session: session, openFallback: openFallback}
	c.startVideoOnly = session.videoOnly
	if recovery.WatchSolo != nil && !source.RoomKind.MultiGuest() {
		c.solo = recovery.WatchSolo(parent, source)
	}
	if session.videoOnly {
		recovery.Log("WARN", "Origin video connected without playable audio. Recording video while waiting for audio.", session.setup, nil)
	} else {
		recovery.Log("INFO", "Native video and audio connected (Origin requested)", session.setup, nil)
	}
	go c.receive(source, session)
	return c, nil
}

func (c *nativeCapture) Close() error {
	c.cancel()
	c.mu.Lock()
	session := c.session
	c.mu.Unlock()
	if session != nil {
		session.Close()
	}
	<-c.done
	c.nextMu.Lock()
	defer c.nextMu.Unlock()
	c.mu.Lock()
	partDone := c.partDone
	c.mu.Unlock()
	if partDone != nil {
		<-partDone
	}
	c.queue.close()
	for _, queue := range c.deferred {
		queue.close()
	}
	c.deferred = nil
	c.clearPreroll()
	c.mu.Lock()
	replacement := c.replacement
	c.mu.Unlock()
	if replacement != nil {
		replacement.Close()
	}
	return nil
}

func (c *nativeCapture) soloState() SoloStatus {
	if c.solo.Status != nil {
		return c.solo.Status()
	}
	return SoloLive
}

func (c *nativeCapture) receive(source Stream, session *nativeMediaSession) {
	defer close(c.done)
	defer func() { session.Close() }()
	order := &nativeMediaOrder{recovery: c.recovery}
	defer func() { order.close() }()
	for {
		frame, err := session.read(c.ctx)
		audioRecoveryFailed := false
		if err == nil {
			if session.videoOnly && !frame.video && order.audioTime.IsZero() && !order.alignedAudio(frame) {
				continue
			}
			if err = order.add(frame, c.queue.push); err == nil {
				continue
			}
			if !errors.Is(err, errNativeMediaOrderClock) {
				c.queue.finish(err)
				return
			}
		} else if c.ctx.Err() == nil && c.soloState() == SoloEnded && audioTrackFailed(err) {
			// Room end can precede the last video packets. The remaining receiver
			// has its own read deadline, so let it reach EOF without reopening audio.
			continue
		} else if c.ctx.Err() == nil && c.soloState() == SoloLive && session.canRecoverAudio(err) {
			if err = c.recoverAudio(&source, session, order, err); err == nil {
				continue
			}
			var track *nativeTrackFailure
			if c.soloState() == SoloEnded && !errors.Is(err, errNativeMediaOrderClock) && !fault.RequiresAction(err) &&
				(!errors.As(err, &track) || track.conn == nil || !track.conn.video) {
				continue
			}
			audioRecoveryFailed = true
			if fault.RequiresAction(err) {
				c.queue.finish(err)
				return
			}
		}
		if c.ctx.Err() != nil {
			c.queue.finish(c.ctx.Err())
			return
		}
		reconnect := newNativeRecoveryLog(err)
		session.Close()
		// Keep media already received before a socket failed. Clock faults
		// deliberately discard the rest of that session's unchecked frames.
		if !errors.Is(err, errNativeMediaOrderClock) {
			if pendingErr := c.drainNativeMedia(session, order, !audioRecoveryFailed); pendingErr != nil && !errors.Is(pendingErr, errNativeMediaOrderClock) {
				c.queue.finish(pendingErr)
				return
			}
		}
		if flushErr := order.flush(nil, c.queue.push); flushErr != nil {
			c.queue.finish(flushErr)
			return
		}
		order.close()
		order = &nativeMediaOrder{recovery: c.recovery}
		c.mu.Lock()
		if c.reconnectErr != nil {
			err = c.reconnectErr
		}
		c.reconnectErr = nil
		c.mu.Unlock()
		recovered, resumed := false, false
		for attempt := 0; c.ctx.Err() == nil; {
			status := c.soloState()
			if status == SoloAway && c.solo.Wait != nil {
				c.recovery.Log("INFO", "Host away. Keeping the recording open until the host returns.", "", nil)
				status = c.solo.Wait(c.ctx)
				resumed = true
				attempt = 0
			}
			if status != SoloLive || c.ctx.Err() != nil {
				c.queue.finish(c.ctx.Err())
				return
			}
			if c.recovery.Refresh == nil {
				c.queue.finish(err)
				return
			}
			if attempt >= nativeRecoveryAttempts {
				break
			}
			if attempt == 0 {
				if resumed {
					c.recovery.Log("INFO", "Reconnecting Origin with the recording open.", c.solo.returnDelay(), nil)
				} else {
					c.recovery.Log("WARN", "Origin stream interrupted. Reconnecting…", "Reopening both Origin media sockets while keeping the recording open.", err)
				}
			} else {
				message := fmt.Sprintf("Origin reconnect failed. Retrying in %s (attempt %d of %d).", nativeRecoveryDelay, attempt+1, nativeRecoveryAttempts)
				c.recovery.Log("WARN", message, "", err)
				if waitHLS(c.ctx, nativeRecoveryDelay) != nil {
					break
				}
			}
			if c.soloState() != SoloLive {
				continue
			}
			attempt++
			reconnect.beginAttempt(attempt)
			ctx, cancel := context.WithTimeout(c.ctx, 25*time.Second)
			fresh, refreshErr := c.refreshOrigin(ctx, source)
			reconnect.refresh = time.Since(reconnect.attemptStarted)
			cancel()
			if c.soloState() != SoloLive {
				continue
			}
			if refreshErr != nil {
				err = reconnect.failure("source refresh", refreshErr)
				continue
			}
			if resumed && fresh.Alive == 1 && (fresh.RoomID == "" || fresh.RoomID == "0") {
				err = reconnect.failure("source refresh", errors.New("could not confirm the returning broadcast"))
				continue
			}
			if fresh.RoomKind == RoomAudioMultiGuest || fresh.RoomKind == RoomHybridMultiGuest {
				kind := "multi-guest"
				if fresh.RoomKind == RoomAudioMultiGuest {
					kind = "audio-only and multi-guest"
				}
				c.recovery.Log("INFO", "Room is now "+kind+". Finalizing the recording.",
					reconnect.details("stopped because the room is now "+kind), nil)
				c.queue.finish(nil)
				return
			}
			if fresh.Alive != 1 || (fresh.UID != 0 && source.UID != 0 && fresh.UID != source.UID) || (fresh.RoomID != "" && source.RoomID != "" && fresh.RoomID != source.RoomID) {
				message := "BIGO reports a different broadcast"
				if fresh.Alive != 1 {
					message = "BIGO reports this broadcast ended"
				}
				c.recovery.Log("INFO", message+". Finalizing the recording.", reconnect.details("stopped because "+message), nil)
				c.queue.finish(nil)
				return
			}
			if fresh.native == nil {
				if fresh.URL() != "" && c.openFallback != nil {
					fallback, openErr := c.openFallback(c.ctx, fresh)
					if openErr == nil {
						c.mu.Lock()
						c.replacement = fallback
						c.mu.Unlock()
						c.recovery.Log("INFO", "Origin unavailable. Switching to web playback.",
							reconnect.details("opened web playback for a new recording file"), nil)
						c.queue.finish(nil)
						return
					}
					err = reconnect.failure("web playback setup", openErr)
					continue
				}
				err = reconnect.failure("source selection", errors.New("BIGO native source is unavailable"))
				continue
			}
			if resumed {
				c.recovery.Log("INFO", "Confirmed the same room. Opening Origin media.", c.solo.returnDelay(), nil)
			}
			next, openErr := openNativeMediaSession(c.ctx, fresh, c.recovery.Report, true)
			if openErr != nil {
				err = reconnect.failure("media setup", openErr)
				continue
			}
			session, source = next, fresh
			c.mu.Lock()
			c.session = session
			c.mu.Unlock()
			if err = c.queue.push(nativeMediaFrame{reset: true, resume: resumed}); err != nil {
				c.queue.finish(err)
				return
			}
			recovered = true
			break
		}
		if !recovered {
			if c.ctx.Err() != nil {
				c.queue.finish(c.ctx.Err())
			} else {
				c.queue.finish(fault.Wrap(fmt.Sprintf("could not restore the native stream after %d attempts: %s", nativeRecoveryAttempts, fault.Reason(err)), err))
			}
			return
		}
		if session.videoOnly {
			c.recovery.Log("WARN", "Origin video resumed without playable audio. Keeping the recording open.", reconnect.details("restored video")+"\n"+session.setup, nil)
		} else {
			c.recovery.Log("INFO", "BIGO media resumed; continuing capture", reconnect.details("restored media")+"\n"+session.setup, nil)
		}
	}
}

func (c *nativeCapture) drainNativeMedia(session *nativeMediaSession, order *nativeMediaOrder, keepAudio bool) error {
	for range len(session.events) {
		frame := <-session.events
		if frame.video || keepAudio {
			if err := order.add(frame, c.queue.push); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *nativeCapture) refreshOrigin(ctx context.Context, source Stream) (Stream, error) {
	if c.recovery.Room != nil && source.RoomID != "" && source.RoomID != "0" {
		roomCtx, cancel := context.WithTimeout(ctx, nativeRoomRefreshTimeout)
		fresh, err := c.recovery.Room(roomCtx, source)
		cancel()
		if errors.Is(err, ErrRoomEnded) {
			return Stream{}, nil
		}
		if err == nil && fresh.Alive == 1 && fresh.RoomID == source.RoomID &&
			(fresh.UID == 0 || source.UID == 0 || fresh.UID == source.UID) &&
			(fresh.native != nil || fresh.RoomKind == RoomAudioMultiGuest || fresh.RoomKind == RoomHybridMultiGuest) {
			return fresh, nil
		}
	}
	return c.recovery.Refresh(ctx)
}

func (c *nativeCapture) reconnect(err error) {
	c.mu.Lock()
	c.reconnectErr = err
	session := c.session
	c.mu.Unlock()
	if session != nil {
		session.Close()
	}
}

func (c *nativeCapture) nextFrame(ctx context.Context) (nativeMediaFrame, error) {
	for len(c.deferred) > 0 {
		f, err := c.deferred[0].next(ctx)
		if errors.Is(err, io.EOF) {
			c.deferred[0].close()
			c.deferred = c.deferred[1:]
			continue
		}
		return f, err
	}
	return c.queue.next(ctx)
}

type nativeAudioConfig [3]byte

func audioConfig(f nativeMediaFrame) nativeAudioConfig {
	if f.codec == 7 {
		return nativeAudioConfig{7, 2, 0}
	}
	if len(f.data) < 7 {
		return nativeAudioConfig{}
	}
	return nativeAudioConfig{f.data[1] & 8, f.data[2] & 0xfc, (f.data[2]&1)<<2 | f.data[3]>>6}
}

func (c *nativeCapture) Next(ctx context.Context) (*CapturePart, error) {
	c.nextMu.Lock()
	defer c.nextMu.Unlock()
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if c.partDone != nil {
		select {
		case <-c.partDone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.clearPreroll()
	if c.guest {
		return c.nextGuestPart(ctx)
	}
	waiting := newNativeFrameQueue(1 << 20)
	defer func() {
		if waiting != nil {
			waiting.close()
		}
	}()
	var first nativeMediaFrame
	videoFrames := 0
	var config nativeAudioConfig
	videoOnly := false
	var boundary *uint32
	var audioPTS uint32
	for !first.key || config == (nativeAudioConfig{}) {
		f, err := c.nextFrame(ctx)
		if err != nil {
			// Even if the media connection fails before the next AAC sample,
			// flush received video into a final video-only file.
			if first.key && ctx.Err() == nil && c.ctx.Err() == nil {
				waiting.finish(err)
				videoOnly = true
				break
			}
			if errors.Is(err, io.EOF) {
				c.mu.Lock()
				replacement := c.replacement
				c.mu.Unlock()
				if replacement != nil {
					part, err := replacement.Next(ctx)
					if err == nil && !c.replacementReason {
						part.Reason = "Native media became unavailable; continuing with web playback"
						c.replacementReason = true
					}
					return part, err
				}
			}
			return nil, err
		}
		if f.reset {
			if first.key {
				if err := waiting.push(f); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !first.key {
			if !f.video || !f.key {
				continue
			}
			first = f
		}
		if !f.video {
			config = audioConfig(f)
			audioPTS = f.pts
		} else if kind, _ := nativeVideoType(f.codec); f.key && boundary == nil {
			initial, _ := nativeVideoType(first.codec)
			if kind != initial {
				pts := f.pts
				boundary = &pts
			}
		}
		if err := waiting.push(f); err != nil {
			return nil, err
		}
		if f.video {
			videoFrames++
			// A replayed keyframe may precede audio already queued for a
			// format change. Always drain that pre-roll before deciding.
			if c.startVideoOnly || len(c.deferred) == 0 && audioWaitExpired(first, f, videoFrames) {
				c.startVideoOnly = false
				videoOnly = true
				break
			}
		}
	}
	codec, err := nativeVideoType(first.codec)
	if err != nil {
		return nil, err
	}
	// A new file gets its own zero-based clock and transport continuity. Socket
	// recovery within this file reuses that clock instead.
	c.clock = &nativeTSClock{}
	reader, writer := io.Pipe()
	done := make(chan struct{})
	c.mu.Lock()
	c.partDone = done
	c.mu.Unlock()
	reason := c.reason
	c.reason = ""
	noAudio := videoOnly
	if boundary != nil && !videoOnly {
		noAudio = int32(audioPTS-*boundary) >= 0
	}
	waiting.finish(nil)
	c.deferred = append([]*nativeFrameQueue{waiting}, c.deferred...)
	waiting = nil
	request := &atomic.Bool{}
	go c.writePart(writer, done, codec, config, noAudio, request)
	return &CapturePart{ReadCloser: reader, Reason: reason, Native: true, Solo: c.solo, RequestSplit: func() { request.Store(true) }}, nil
}

func (c *nativeCapture) rememberVideo(f nativeMediaFrame) error {
	if !f.video {
		return nil
	}
	if f.key {
		c.gops = append(c.gops, nativeVideoGOP{pts: f.pts, frames: newNativeFrameQueue(256 << 10)})
		if !c.guest {
			// A muted host can go hours without an audio watermark. Retain
			// only the video needed for late audio within the clock tolerance.
			c.advancePreroll(f.pts - 10000)
		}
	}
	if len(c.gops) == 0 {
		return nil
	}
	return c.gops[len(c.gops)-1].frames.push(f)
}

func (c *nativeCapture) advancePreroll(pts uint32) {
	// Video and audio arrive independently. Keep the keyframe preceding the
	// audio watermark even when newer video keyframes have already arrived.
	for len(c.gops) > 1 && int32(pts-c.gops[1].pts) >= 0 {
		c.gops[0].frames.close()
		c.gops[0] = nativeVideoGOP{}
		c.gops = c.gops[1:]
	}
}

func (c *nativeCapture) clearPreroll() {
	for _, gop := range c.gops {
		gop.frames.close()
	}
	c.gops = nil
}

func (c *nativeCapture) writePart(writer *io.PipeWriter, done chan struct{}, codec byte, config nativeAudioConfig, noAudio bool, request *atomic.Bool) {
	defer close(done)
	stop := context.AfterFunc(c.ctx, func() { writer.CloseWithError(c.ctx.Err()) })
	defer stop()
	mux := nativeTSMux{out: writer, clock: c.clock, noAudio: noAudio, opus: config[0] == 7, ordered: !c.guest, startWithAudio: c.guest, videoCodec: codec, timing: c.timing}
	draining := false
	warnedPrefix := false
	for {
		f, err := c.nextFrame(c.ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			writer.CloseWithError(err)
			return
		}
		if f.cut {
			c.guestStartupCut()
			writer.Close()
			return
		}
		if f.reset {
			c.clearPreroll()
			if !c.guest {
				c.videoHeaders = nativeVideoHeaders{}
			}
			mux = nativeTSMux{out: writer, clock: c.clock, resume: f.resume, noAudio: noAudio, opus: config[0] == 7, ordered: !c.guest, timing: c.timing}
			draining = false
			continue
		}
		if draining {
			continue
		}
		retained := f
		if f.video {
			boundary, headersReady := c.videoHeaders.prepare(f)
			retained = boundary
			if c.guest {
				f = boundary
			}
			fresh, err := nativeVideoType(f.codec)
			if err != nil {
				writer.CloseWithError(err)
				return
			}
			timed := fresh == codec && headersReady && mux.splitDue(f, c.splitInterval)
			sized := fresh == codec && headersReady && mux.started && request.Load()
			if fresh != codec || timed || sized {
				if !f.key {
					if !warnedPrefix && c.recovery.Report != nil {
						c.recovery.Report("WARN", "Video encoding changed without a keyframe; waiting for decodable video")
						warnedPrefix = true
					}
					continue
				}
				reason := "Video encoding changed; continuing in a new recording"
				if timed || sized {
					f = boundary
					reason = "Recording split interval reached; continuing in a new file"
					if sized {
						reason = "Recording file size reached; continuing in a new file"
					}
				}
				// Audio travels on an independent socket. Keep this file open
				// until audio reaches the new keyframe, otherwise late samples
				// from before the cut would be discarded by the next file.
				reason, err = c.videoBoundary(f, &mux, config, reason)
				if err != nil {
					writer.CloseWithError(err)
					return
				}
				c.reason = reason
				writer.Close()
				return
			}
		} else if audioConfig(f) != config {
			if len(c.gops) == 0 {
				writer.CloseWithError(errors.New("BIGO audio encoding changed without a retained video keyframe"))
				return
			}
			// Retain a short video pre-roll rather than losing audio while
			// waiting for another keyframe. Only video overlaps the old file.
			if noAudio && !c.guest {
				c.advancePreroll(f.pts)
			}
			tail := newNativeFrameQueue(1 << 20)
			if err := tail.push(f); err != nil {
				tail.close()
				writer.CloseWithError(err)
				return
			}
			tail.finish(nil)
			c.prependPreroll(tail)
			c.reason = "Audio encoding changed; continuing in a new recording with video pre-roll"
			if noAudio && !c.guest {
				c.reason = "Origin audio became available. Continuing in a new file with video and audio."
			}
			writer.Close()
			return
		}
		if err = mux.writeFrame(f); err != nil {
			if c.ctx.Err() != nil || errors.Is(err, io.ErrClosedPipe) {
				writer.CloseWithError(err)
				return
			}
			var clockErr nativeClockError
			if c.guest && errors.As(err, &clockErr) {
				writer.CloseWithError(c.continueGuestClock(f))
				return
			}
			if c.recovery.Refresh == nil {
				writer.CloseWithError(err)
				return
			}
			draining = true
			c.reconnect(err)
			continue
		}
		if err := c.rememberVideo(retained); err != nil {
			writer.CloseWithError(err)
			return
		}
		if !f.video {
			c.advancePreroll(f.pts)
		}
	}
}

func (c *nativeCapture) prependPreroll(tail *nativeFrameQueue) {
	queues := make([]*nativeFrameQueue, 0, len(c.gops)+1+len(c.deferred))
	for _, gop := range c.gops {
		gop.frames.finish(nil)
		queues = append(queues, gop.frames)
	}
	queues = append(queues, tail)
	c.deferred = append(queues, c.deferred...)
	c.gops = nil
}

func (c *nativeCapture) videoBoundary(first nativeMediaFrame, mux *nativeTSMux, config nativeAudioConfig, reason string) (string, error) {
	queue := newNativeFrameQueue(1 << 20)
	if err := queue.push(first); err != nil {
		queue.close()
		return "", err
	}
	videoFrames := 1
	for !mux.noAudio {
		f, err := c.nextFrame(c.ctx)
		if err != nil {
			if c.ctx.Err() != nil {
				queue.close()
				return "", err
			}
			if errors.Is(err, io.EOF) {
				err = nil
			}
			queue.finish(err)
			break
		}
		if !f.video && !f.reset && !f.cut && int32(f.pts-first.pts) < 0 {
			// A late audio configuration change can precede this video cut.
			// Roll that change first, retaining the already-buffered video.
			if audioConfig(f) != config {
				if err = queue.push(f); err != nil {
					queue.close()
					return "", err
				}
				queue.finish(nil)
				c.prependPreroll(queue)
				return "Audio encoding changed; continuing in a new recording with video pre-roll", nil
			}
			if err = mux.writeFrame(f); err != nil {
				queue.close()
				return "", err
			}
			c.advancePreroll(f.pts)
			continue
		}
		if err = queue.push(f); err != nil {
			queue.close()
			return "", err
		}
		if f.reset || f.cut || (!f.video && int32(f.pts-first.pts) >= 0) {
			break
		}
		if f.video {
			videoFrames++
			if !c.guest && audioWaitExpired(first, f, videoFrames) {
				break
			}
		}
	}
	queue.finish(nil)
	c.deferred = append([]*nativeFrameQueue{queue}, c.deferred...)
	return reason, nil
}
