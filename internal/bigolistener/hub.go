package bigolistener

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"bigo-live-recorder/internal/fault"
	"bigo-live-recorder/internal/network"
)

const (
	hubRestartDebounce  = 250 * time.Millisecond
	hubMinRetryDelay    = 2 * time.Second
	hubMaxRetryDelay    = 30 * time.Second
	hubBootstrapTimeout = 45 * time.Second
	targetMinRetryDelay = 30 * time.Second
	targetMaxRetryDelay = 5 * time.Minute
)

var errHubReconfigured = errors.New("BIGO native listener configuration changed")

type watcher struct {
	publicID  string
	targetUID uint32
	events    chan Notification
}

// Notification tells a monitor why the shared Linkd listener woke it. BIGO's
// compact NewLive frame sometimes omits the target identity; those frames must
// be verified against the monitored accounts but must not be presented as a
// confirmed live-start notification for each account.
type Notification struct {
	Attributed            bool // A live alert identified this streamer.
	SubscriptionRecovered bool // BIGO accepted a previously rejected subscription.
}

type target struct {
	publicID string
	uid      uint32
}

type targetRejection struct {
	err     error
	retryAt time.Time
	delay   time.Duration
}

// RuntimeStatus is a local snapshot of the native listener. Reading it never
// performs a BIGO API request or changes the connection.
type RuntimeStatus struct {
	State        string `json:"state"`
	Message      string `json:"message"`
	Connected    bool   `json:"connected"`
	ReadyTargets int    `json:"ready_targets"`
	TotalTargets int    `json:"total_targets"`
	confirmed    *subscriptions
}

// Keep snapshots comparable and never share the worker's mutable setup maps.
type subscriptions struct{ uids map[uint32]bool }

// Confirmed requires both an active connection and BIGO's acknowledgement of
// the follow and live-notice settings for this UID.
func (s RuntimeStatus) Confirmed(uid uint32) bool {
	return s.Connected && uid != 0 && s.confirmed != nil && s.confirmed.uids[uid]
}

type hubSnapshot struct {
	version   uint64
	configKey string
	deviceID  string
	route     *network.Route
	targets   []target
}

// SessionSource obtains a fresh messaging ticket on each connection attempt.
// It must honor cancellation; no ticket is periodically refreshed while connected.
type SessionSource func(context.Context, string) (Session, error)

type hubClient interface {
	Close() error
	addFollow(context.Context, uint32) error
	enableLiveNotice(context.Context, uint32) error
	waitLiveEvent(context.Context) (liveEvent, error)
}

type hubDialFunc func(context.Context, Session) (hubClient, string, error)

// Hub owns one shared authenticated Linkd connection for every monitored BIGO
// streamer. Parallel native logins using the same account can displace each
// other, so individual monitors subscribe to this shared connection.
type Hub struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu               sync.Mutex
	enabled          bool
	usable           bool
	configKey        string
	deviceID         string
	route            *network.Route
	source           SessionSource
	watchers         map[uint64]*watcher
	nextWatcher      uint64
	version          uint64
	wake             chan struct{}
	connectionCancel context.CancelFunc
	waitCancel       context.CancelFunc
	lastError        string
	dial             hubDialFunc
	status           RuntimeStatus

	activeClientMu sync.Mutex
	activeClient   *linkdClient

	info    func(string)
	warning func(string)
	failure func(string, error)
	wg      sync.WaitGroup
}

// NewHub starts a dormant shared listener. Source is invoked only when a
// connection is needed; every monitored target uses that same connection.
func NewHub(parent context.Context, source SessionSource, info, warning func(string), failure func(string, error)) *Hub {
	ctx, cancel := context.WithCancel(parent)
	h := &Hub{
		ctx: ctx, cancel: cancel,
		source:   source,
		watchers: make(map[uint64]*watcher),
		wake:     make(chan struct{}, 1),
		info:     info,
		warning:  warning,
		failure:  failure,
		status: RuntimeStatus{
			State:   "initializing",
			Message: "Initializing the BIGO native listener.",
		},
		dial: func(ctx context.Context, session Session) (hubClient, string, error) {
			return dialLinkd(ctx, session, dialOneLinkd)
		},
	}
	h.wg.Add(1)
	go h.run()
	return h
}

// Close stops the shared connection and waits for its worker to exit.
func (h *Hub) Close() {
	h.cancel()
	h.mu.Lock()
	if h.connectionCancel != nil {
		h.connectionCancel()
	}
	if h.waitCancel != nil {
		h.waitCancel()
	}
	h.status = RuntimeStatus{State: "stopped", Message: "The BIGO native listener is stopped."}
	h.mu.Unlock()
	h.wg.Wait()
}

// Status returns the listener's current in-memory state. It is intentionally a
// cheap local read so the settings UI can refresh it without polling BIGO.
func (h *Hub) Status() RuntimeStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

// Query sends a raw Linkd frame on the shared authenticated connection and
// waits for the matching response URI. It reuses the listener's existing
// connection instead of opening a second one (BIGO allows only one active
// Linkd session per account). Returns ErrNoConnection when no Linkd session
// is currently established.
func (h *Hub) Query(ctx context.Context, requestURI, responseURI int32, body []byte) (linkdFrame, error) {
	return h.QueryMatch(ctx, requestURI, responseURI, body, nil)
}

// QueryMatch multiplexes a request onto the listener's connection. Match checks
// the response's request sequence, and its target identity where available;
// it runs on the sole reader and must not block or call back into the hub.
// Canceled queries never consume a later request's correctly matched response.
func (h *Hub) QueryMatch(ctx context.Context, requestURI, responseURI int32, body []byte, match func([]byte) bool) (linkdFrame, error) {
	return h.QueryAccount(ctx, requestURI, responseURI, func(uint32) ([]byte, func([]byte) bool, error) {
		return body, match, nil
	})
}

// QueryAccount builds a request using the same authenticated account that will
// send it. An account change cannot mix another session's UID into the request.
// Its matcher runs on the sole reader and must not block or call into the hub.
func (h *Hub) QueryAccount(ctx context.Context, requestURI, responseURI int32, build func(uint32) ([]byte, func([]byte) bool, error)) (linkdFrame, error) {
	if err := ctx.Err(); err != nil {
		return linkdFrame{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, linkdIOTimeout)
	defer cancel()
	h.activeClientMu.Lock()
	client := h.activeClient
	h.activeClientMu.Unlock()
	if client == nil {
		return linkdFrame{}, ErrNoConnection
	}
	body, match, err := build(client.session.UID)
	if err != nil {
		return linkdFrame{}, err
	}
	return client.query(ctx, requestURI, responseURI, body, match)
}

// ErrNoConnection is returned when a query is attempted before the Linkd
// session is established.
var ErrNoConnection = errors.New("BIGO Linkd connection is not established")

// Configure applies the current preference and cookie identity. It returns
// true when native listening is selected, even if the cookie is not currently
// usable. Native mode never silently falls back to API polling.
func (h *Hub) Configure(enabled bool, cookie, deviceID string, routes ...*network.Route) bool {
	var route *network.Route
	if len(routes) > 0 {
		route = routes[0]
	}
	hash := sha256.Sum256([]byte(cookie + "\x00" + deviceID + "\x00" + route.Key()))
	key := fmt.Sprintf("%t:%x", enabled, hash)

	h.mu.Lock()
	if h.configKey == key {
		selected := h.enabled
		h.mu.Unlock()
		return selected
	}
	h.mu.Unlock()

	var err error
	switch {
	case strings.TrimSpace(cookie) == "":
		err = errors.New("Paste your BIGO uniqid cookie in Settings to connect")
	case strings.TrimSpace(deviceID) == "":
		err = errors.New("BIGO listener device identity is missing")
	case h.source == nil:
		err = errors.New("BIGO listener credential source is unavailable")
	}

	h.mu.Lock()
	if h.configKey == key {
		result := h.enabled
		h.mu.Unlock()
		return result
	}
	h.configKey = key
	h.enabled = enabled
	h.usable = err == nil
	h.deviceID = deviceID
	h.route = route
	h.version++
	switch {
	case !enabled:
		h.status = RuntimeStatus{State: "disabled", Message: "Native listening is disabled; regular polling is selected."}
	case err != nil:
		h.status = RuntimeStatus{State: "error", Message: err.Error()}
	case len(h.watchers) == 0:
		h.status = RuntimeStatus{State: "idle", Message: "Waiting for an active BIGO monitor."}
	default:
		h.status = RuntimeStatus{
			State:        "connecting",
			Message:      "Connecting to BIGO live notifications.",
			TotalTargets: h.uniqueTargetCountLocked(),
		}
	}
	h.signalConfigChangeLocked()
	h.mu.Unlock()
	if enabled && err != nil && h.warning != nil {
		h.warning("BIGO native listening is inactive: " + err.Error())
	}
	return enabled
}

// Subscribe registers a public BIGO id and numeric provider uid. The returned
// channel coalesces repeated notifications until the monitor consumes one.
func (h *Hub) Subscribe(publicID string, targetUID uint32) (<-chan Notification, func(), error) {
	publicID = strings.TrimSpace(publicID)
	if publicID == "" || targetUID == 0 {
		return nil, nil, fmt.Errorf("invalid BIGO listener target id=%q uid=%d", publicID, targetUID)
	}
	h.mu.Lock()
	h.nextWatcher++
	id := h.nextWatcher
	w := &watcher{publicID: publicID, targetUID: targetUID, events: make(chan Notification, 1)}
	h.watchers[id] = w
	h.version++
	if h.enabled && h.usable {
		h.status.State = "connecting"
		h.status.Message = "Updating BIGO native subscriptions."
		h.status.TotalTargets = h.uniqueTargetCountLocked()
	}
	h.signalTargetChangeLocked()
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, exists := h.watchers[id]; exists {
				delete(h.watchers, id)
				h.version++
				if h.enabled && h.usable && len(h.watchers) == 0 {
					h.status = RuntimeStatus{State: "idle", Message: "Waiting for an active BIGO monitor."}
				} else if h.status.confirmed != nil && !h.watchingLocked(targetUID) {
					uids := maps.Clone(h.status.confirmed.uids)
					delete(uids, targetUID)
					h.status = connectedStatus(uids, h.uniqueTargetCountLocked())
				}
				h.signalTargetChangeLocked()
			}
			h.mu.Unlock()
		})
	}
	return w.events, unsubscribe, nil
}

func (h *Hub) watchingLocked(uid uint32) bool {
	for _, w := range h.watchers {
		if w.targetUID == uid {
			return true
		}
	}
	return false
}

func (h *Hub) uniqueTargetCountLocked() int {
	targets := make(map[uint32]struct{}, len(h.watchers))
	for _, watcher := range h.watchers {
		targets[watcher.targetUID] = struct{}{}
	}
	return len(targets)
}

func (h *Hub) signalConfigChangeLocked() {
	if h.connectionCancel != nil {
		h.connectionCancel()
	}
	if h.waitCancel != nil {
		h.waitCancel()
		h.waitCancel = nil
	}
	h.signalWakeLocked()
}

func (h *Hub) signalTargetChangeLocked() {
	// Target changes interrupt only the passive event wait. Setup commands are
	// allowed to finish so an applied follow is never blindly repeated after
	// its response was lost to cancellation.
	if h.waitCancel != nil {
		h.waitCancel()
		h.waitCancel = nil
	}
	h.signalWakeLocked()
}

func (h *Hub) signalWakeLocked() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *Hub) drainWake() {
	select {
	case <-h.wake:
	default:
	}
}

func (h *Hub) snapshot() (hubSnapshot, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.enabled || !h.usable || len(h.watchers) == 0 {
		return hubSnapshot{}, false
	}
	byUID := make(map[uint32]string, len(h.watchers))
	for _, w := range h.watchers {
		byUID[w.targetUID] = w.publicID
	}
	targets := make([]target, 0, len(byUID))
	for uid, publicID := range byUID {
		targets = append(targets, target{publicID: publicID, uid: uid})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].uid < targets[j].uid })
	return hubSnapshot{version: h.version, configKey: h.configKey, deviceID: h.deviceID, route: h.route, targets: targets}, true
}

func (h *Hub) run() {
	defer h.wg.Done()
	retryDelay := hubMinRetryDelay
	confirmedKey := ""
	followed := make(map[uint32]bool)
	subscribed := make(map[uint32]bool)
	rejected := make(map[uint32]targetRejection)
	for {
		snapshot, ready := h.snapshot()
		if !ready {
			select {
			case <-h.ctx.Done():
				return
			case <-h.wake:
				continue
			}
		}

		// Restored monitors subscribe in a short burst; coalesce them into one
		// login instead of reconnecting once for every target.
		select {
		case <-h.ctx.Done():
			return
		case <-h.wake:
			continue
		case <-time.After(hubRestartDebounce):
		}
		snapshot, ready = h.snapshot()
		if !ready {
			continue
		}
		if snapshot.configKey != confirmedKey {
			confirmedKey = snapshot.configKey
			clear(followed)
			clear(subscribed)
			clear(rejected)
		}
		forgetInactiveTargets(snapshot.targets, followed, subscribed, rejected)
		h.setStatus(RuntimeStatus{
			State:        "connecting",
			Message:      "Connecting to BIGO live notifications.",
			TotalTargets: len(snapshot.targets),
		})

		connectionCtx, connectionCancel := context.WithCancel(h.ctx)
		h.mu.Lock()
		h.connectionCancel = connectionCancel
		h.mu.Unlock()
		// Close the small race between taking the debounced snapshot and making
		// the connection cancellation visible to Configure.
		latest, stillReady := h.snapshot()
		if !stillReady || latest.configKey != snapshot.configKey {
			connectionCancel()
			h.mu.Lock()
			h.connectionCancel = nil
			h.mu.Unlock()
			continue
		}
		snapshot = latest
		err := h.connectAndListen(connectionCtx, snapshot, followed, subscribed, rejected)
		connectionCancel()
		h.mu.Lock()
		h.connectionCancel = nil
		currentConfigKey := h.configKey
		h.mu.Unlock()

		if h.ctx.Err() != nil {
			return
		}
		if errors.Is(err, errHubReconfigured) || currentConfigKey != snapshot.configKey {
			retryDelay = hubMinRetryDelay
			continue
		}
		if err != nil {
			h.reportConnectionError(err)
		}
		select {
		case <-h.ctx.Done():
			return
		case <-h.wake:
			retryDelay = hubMinRetryDelay
		case <-time.After(retryDelay):
			if retryDelay < hubMaxRetryDelay {
				retryDelay *= 2
				if retryDelay > hubMaxRetryDelay {
					retryDelay = hubMaxRetryDelay
				}
			}
		}
	}
}

func forgetInactiveTargets(targets []target, followed, subscribed map[uint32]bool, rejected map[uint32]targetRejection) {
	active := make(map[uint32]bool, len(targets))
	for _, target := range targets {
		active[target.uid] = true
	}
	for uid := range followed {
		if !active[uid] {
			delete(followed, uid)
		}
	}
	for uid := range subscribed {
		if !active[uid] {
			delete(subscribed, uid)
		}
	}
	for uid := range rejected {
		if !active[uid] {
			delete(rejected, uid)
		}
	}
}

func (h *Hub) connectAndListen(
	ctx context.Context,
	snapshot hubSnapshot,
	followed map[uint32]bool,
	subscribed map[uint32]bool,
	rejected map[uint32]targetRejection,
) error {
	if snapshot.route != nil {
		ctx = network.WithRoute(ctx, snapshot.route)
	}
	bootstrapCtx, cancelBootstrap := context.WithTimeout(ctx, hubBootstrapTimeout)
	session, err := h.source(bootstrapCtx, snapshot.deviceID)
	cancelBootstrap()
	if err != nil {
		return fmt.Errorf("refresh BIGO messaging ticket: %w", err)
	}
	latest, ready := h.snapshot()
	if ctx.Err() != nil || !ready || latest.configKey != snapshot.configKey {
		return errHubReconfigured
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, hubBootstrapTimeout)
	client, _, err := h.dial(dialCtx, session)
	cancelDial()
	if err != nil {
		return err
	}
	connClient, ok := client.(*linkdClient)
	if ok {
		h.activeClientMu.Lock()
		h.activeClient = connClient
		h.activeClientMu.Unlock()
		defer func() {
			h.activeClientMu.Lock()
			if h.activeClient == connClient {
				h.activeClient = nil
			}
			h.activeClientMu.Unlock()
		}()
	}
	defer client.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stopClose()
	activeSnapshot, ready := h.snapshot()
	if !ready || activeSnapshot.configKey != snapshot.configKey {
		return errHubReconfigured
	}
	h.drainWake()
	announcedVersion := ^uint64(0)
	var notices noticeRouter
	defer func() {
		// A disconnect must not strand an unresolved hint. Account changes
		// and shutdown discard it instead of waking a different session.
		if notices.unresolved() && ctx.Err() == nil {
			latest, ready := h.snapshot()
			if ready && latest.configKey == snapshot.configKey {
				h.dispatch(noticeIdentity{})
			}
		}
	}()
	for {
		forgetInactiveTargets(activeSnapshot.targets, followed, subscribed, rejected)
		readyTargetCount, err := h.setupTargets(ctx, client, activeSnapshot.targets, followed, subscribed, rejected)
		if err != nil {
			return err
		}

		latest, ready := h.snapshot()
		if !ready || latest.configKey != snapshot.configKey {
			return errHubReconfigured
		}
		if latest.version != activeSnapshot.version {
			activeSnapshot = latest
			h.drainWake()
			continue
		}

		h.mu.Lock()
		h.lastError = ""
		h.mu.Unlock()
		if announcedVersion != activeSnapshot.version && h.info != nil {
			h.info(subscriptionMessage(readyTargetCount, len(activeSnapshot.targets)))
			announcedVersion = activeSnapshot.version
		}
		h.setConnectedStatus(activeSnapshot, subscribed)
		if notices.expire(time.Now()) {
			h.dispatch(noticeIdentity{})
		}

		var waitCtx context.Context
		var waitCancel context.CancelFunc
		retryAt, _ := nextTargetRetry(rejected)
		if deadline := notices.deadline(); !deadline.IsZero() && (retryAt.IsZero() || deadline.Before(retryAt)) {
			retryAt = deadline
		}
		if !retryAt.IsZero() {
			waitCtx, waitCancel = context.WithDeadline(ctx, retryAt)
		} else {
			waitCtx, waitCancel = context.WithCancel(ctx)
		}
		h.mu.Lock()
		h.waitCancel = waitCancel
		currentVersion := h.version
		currentConfigKey := h.configKey
		h.mu.Unlock()
		if currentVersion != activeSnapshot.version || currentConfigKey != snapshot.configKey {
			waitCancel()
			h.clearWaitCancel()
			latest, ready = h.snapshot()
			if !ready || latest.configKey != snapshot.configKey {
				return errHubReconfigured
			}
			activeSnapshot = latest
			h.drainWake()
			continue
		}

		event, err := client.waitLiveEvent(waitCtx)
		waitExpired := errors.Is(waitCtx.Err(), context.DeadlineExceeded)
		waitCancel()
		h.clearWaitCancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if waitExpired && errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			latest, ready = h.snapshot()
			if !ready || latest.configKey != snapshot.configKey {
				return errHubReconfigured
			}
			if ready && latest.configKey == snapshot.configKey && latest.version != activeSnapshot.version && errors.Is(err, context.Canceled) {
				activeSnapshot = latest
				h.drainWake()
				continue
			}
			return err
		}
		if identity, ready := notices.accept(time.Now(), event); ready {
			h.dispatch(identity)
		}
	}
}

func (h *Hub) setStatus(status RuntimeStatus) {
	h.mu.Lock()
	h.status = status
	h.mu.Unlock()
}

func (h *Hub) setConnectedStatus(snapshot hubSnapshot, subscribed map[uint32]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// A configuration or target change can overtake a completed setup.
	if h.configKey != snapshot.configKey || h.version != snapshot.version || h.ctx != nil && h.ctx.Err() != nil {
		return
	}
	if h.status.Connected && h.status.State != "connecting" && h.status.TotalTargets == len(snapshot.targets) &&
		h.status.confirmed != nil && maps.Equal(h.status.confirmed.uids, subscribed) {
		return
	}
	h.status = ConnectedStatus(subscribed, len(snapshot.targets))
}

// ConnectedStatus snapshots the UIDs with confirmed native notifications.
func ConnectedStatus(subscribed map[uint32]bool, total int) RuntimeStatus {
	return connectedStatus(maps.Clone(subscribed), total)
}

func connectedStatus(subscribed map[uint32]bool, total int) RuntimeStatus {
	ready := len(subscribed)
	status := RuntimeStatus{Connected: true, ReadyTargets: ready, TotalTargets: total}
	status.confirmed = &subscriptions{subscribed}
	status.Message = subscriptionMessage(ready, total)
	switch {
	case total > 0 && ready == total:
		status.State = "connected"
	case ready > 0:
		status.State = "partial"
	default:
		status.State = "unavailable"
	}
	return status
}

func subscriptionMessage(ready, total int) string {
	if total > 0 && ready == total {
		return fmt.Sprintf("Listening for live notifications for %d BIGO streamer(s).", total)
	}
	return fmt.Sprintf("Live-notification connection established; %d/%d subscriptions ready. Remaining subscriptions will retry automatically.", ready, total)
}

func (h *Hub) warn(message string, err error) {
	if h.failure != nil {
		h.failure(message, err)
	} else if h.warning != nil {
		h.warning(message)
	}
}

func (h *Hub) clearWaitCancel() {
	h.mu.Lock()
	h.waitCancel = nil
	h.mu.Unlock()
}

func (h *Hub) setupTargets(
	ctx context.Context,
	client hubClient,
	targets []target,
	followed map[uint32]bool,
	subscribed map[uint32]bool,
	rejected map[uint32]targetRejection,
) (int, error) {
	readyTargetCount := 0
	for _, target := range targets {
		rejection, retry := rejected[target.uid]
		if retry && time.Now().Before(rejection.retryAt) {
			continue
		}
		if !followed[target.uid] {
			if err := client.addFollow(ctx, target.uid); err != nil {
				wrapped := fmt.Errorf("subscribe BIGO target %s: %w", target.publicID, err)
				if h.rejectTarget(target, wrapped, rejected) {
					continue
				}
				return readyTargetCount, wrapped
			}
			followed[target.uid] = true
		}
		if !subscribed[target.uid] {
			if err := client.enableLiveNotice(ctx, target.uid); err != nil {
				wrapped := fmt.Errorf("enable BIGO notification for %s: %w", target.publicID, err)
				if h.rejectTarget(target, wrapped, rejected) {
					continue
				}
				return readyTargetCount, wrapped
			}
			subscribed[target.uid] = true
		}
		if retry {
			// A broadcast could have started while either step was rejected.
			delete(rejected, target.uid)
			h.mu.Lock()
			if ctx.Err() == nil {
				h.notifyLocked(noticeIdentity{uid: target.uid}, Notification{SubscriptionRecovered: true})
			}
			h.mu.Unlock()
		}
		readyTargetCount++
	}
	return readyTargetCount, nil
}

func (h *Hub) rejectTarget(target target, err error, rejected map[uint32]targetRejection) bool {
	if !errors.Is(err, errProtocolRejected) {
		return false
	}
	delay := targetMinRetryDelay
	if previous, exists := rejected[target.uid]; exists && previous.delay > 0 {
		delay = previous.delay * 2
		if delay > targetMaxRetryDelay {
			delay = targetMaxRetryDelay
		}
	}
	rejected[target.uid] = targetRejection{err: err, retryAt: time.Now().Add(delay), delay: delay}
	h.warn(fmt.Sprintf("BIGO rejected the live-notification subscription for %s. Retrying this subscription in %s; the listener connection remains open.", target.publicID, delay), err)
	return true
}

func nextTargetRetry(rejected map[uint32]targetRejection) (time.Time, bool) {
	var earliest time.Time
	for _, rejection := range rejected {
		if earliest.IsZero() || rejection.retryAt.Before(earliest) {
			earliest = rejection.retryAt
		}
	}
	return earliest, !earliest.IsZero()
}

func (h *Hub) reportConnectionError(err error) {
	if err == nil || h.ctx.Err() != nil {
		return
	}
	message := "Live-notification connection interrupted: " + fault.Reason(err) + ". Reconnecting automatically."
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		message = "The live-notification connection closed. Reconnecting automatically."
	}
	// Local reconfiguration cancels its connection intentionally. It must not
	// leave the UI displaying a failure that the user needs to fix.
	if errors.Is(err, context.Canceled) {
		message = "Live-notification connection restarting. Reconnecting automatically."
	}
	h.mu.Lock()
	repeated := message == h.lastError
	h.lastError = message
	ready, total := h.status.ReadyTargets, h.uniqueTargetCountLocked()
	h.status = RuntimeStatus{
		State:        "retrying",
		Message:      message,
		ReadyTargets: 0,
		TotalTargets: total,
	}
	h.mu.Unlock()
	if !repeated && !errors.Is(err, context.Canceled) {
		h.warn(message, fault.WithDetails(err, fmt.Sprintf("Native notification listener interrupted. Targets ready before interruption: %d of %d.", ready, total)))
	} else if !repeated && h.info != nil {
		h.info(message)
	}
}

func (h *Hub) dispatch(identity noticeIdentity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notifyLocked(identity, Notification{Attributed: identity.known()})
}

func (h *Hub) notifyLocked(identity noticeIdentity, notification Notification) {
	for _, w := range h.watchers {
		if identity.uid != 0 && w.targetUID != identity.uid {
			continue
		}
		if identity.uid == 0 && identity.publicID != "" && w.publicID != identity.publicID {
			continue
		}
		// One buffered wakeup can carry both a live alert and a recovery.
		// Only the hub writes to the single-slot channel, under h.mu.
		merged := notification
		select {
		case queued := <-w.events:
			merged.Attributed = merged.Attributed || queued.Attributed
			merged.SubscriptionRecovered = merged.SubscriptionRecovered || queued.SubscriptionRecovered
		default:
		}
		w.events <- merged
	}
}
