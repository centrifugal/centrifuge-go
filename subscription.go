package centrifuge

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/centrifugal/fdelta"
	"github.com/centrifugal/protocol"
)

// SubState represents state of Subscription.
type SubState string

// Different states of Subscription.
const (
	SubStateUnsubscribed SubState = "unsubscribed"
	SubStateSubscribing  SubState = "subscribing"
	SubStateSubscribed   SubState = "subscribed"
)

// DeltaType represents type of delta used for Subscription.
type DeltaType string

const (
	// DeltaTypeNone means that no delta is used for this subscription.
	DeltaTypeNone DeltaType = ""
	// DeltaTypeFossil means Fossil-based delta.
	DeltaTypeFossil DeltaType = "fossil"
)

// SubscriptionConfig allows setting Subscription options.
type SubscriptionConfig struct {
	// Data is an arbitrary data to pass to a server in each subscribe request.
	Data []byte
	// Token for Subscription.
	Token string
	// GetToken called to get or refresh private channel subscription token.
	GetToken func(SubscriptionTokenEvent) (string, error)
	// Positioned flag asks server to make Subscription positioned. Only makes sense
	// in channels with history stream on.
	Positioned bool
	// Recoverable flag asks server to make Subscription recoverable. Only makes sense
	// in channels with history stream on.
	Recoverable bool
	// Since is a stream position to start from: the first subscribe recovers
	// publications after it. Later the SDK uses the position it has reached.
	// The zero StreamPosition means the beginning of the stream: if the history
	// doesn't go back that far, SubscribedEvent has Recovered false and nothing
	// is recovered. In cache recovery mode it gives the latest publication.
	// Only makes sense in channels with recovery on. With GetState too, Since is
	// tried first, and GetState is called only if the server can't recover from it.
	Since *StreamPosition
	// JoinLeave flag asks server to push join/leave messages.
	JoinLeave bool
	// Delta allows to specify delta type for the subscription. By default, no delta is used.
	Delta DeltaType
	// TagsFilter sets a server-side publication filter based on publication tags.
	// When set, the server delivers only publications whose tags match the
	// filter. Must be enabled for the namespace on the server (allow_tags_filter)
	// and cannot be combined with Delta. Build with the Filter* helpers.
	TagsFilter *FilterNode
	// MinResubscribeDelay is the minimum delay between resubscription attempts.
	// This delay is jittered.
	// Zero value means 200 * time.Millisecond.
	MinResubscribeDelay time.Duration
	// MaxResubscribeDelay is the maximum delay between resubscription attempts.
	// Zero value means 20 * time.Second.
	MaxResubscribeDelay time.Duration
	// GetState called to load the app's current state and stream position.
	// Requires Centrifugo >= 6.8.0.
	//
	// The SDK calls this:
	// - On initial subscribe (no saved position)
	// - On reconnect when recovery fails (server returns error 112 —
	//   unrecoverable position)
	//
	// NOT called on reconnects where the server successfully recovers missed
	// publications — in that case the recovered publications arrive as events
	// and GetState is skipped.
	//
	// The app should load its data from its own source of truth (database,
	// API), render it, and return the stream position. The SDK subscribes with
	// recovery from the returned position, so any publications between the
	// state read and the subscribe are delivered as publication events.
	//
	// IMPORTANT: inside GetState, read the stream position FIRST, then read
	// your data. This ensures the position is a lower bound — any data loaded
	// after the position read is guaranteed to be included. The reverse order
	// can produce gaps.
	//
	// Recovered publications may overlap with data already loaded in GetState.
	// This works correctly when updates are idempotent (applying the same
	// update twice produces the same result). For non-idempotent updates,
	// deduplicate by publication offset.
	//
	// On error, the SDK emits an error event with SubscriptionGetStateError
	// and retries with backoff.
	GetState func(SubscriptionGetStateEvent) (StreamPosition, error)
}

func newSubscription(c *Client, channel string, config ...SubscriptionConfig) *Subscription {
	var resubscribeStrategy reconnectStrategy
	var minResubscribeDelay, maxResubscribeDelay time.Duration
	if len(config) == 1 {
		minResubscribeDelay = config[0].MinResubscribeDelay
		maxResubscribeDelay = config[0].MaxResubscribeDelay
	}
	resubscribeStrategy = newBackoffReconnect(minResubscribeDelay, maxResubscribeDelay)
	s := &Subscription{
		Channel:             channel,
		centrifuge:          c,
		state:               SubStateUnsubscribed,
		events:              newSubscriptionEventHub(),
		subFutures:          make(map[uint64]subFuture),
		resubscribeStrategy: resubscribeStrategy,
	}
	if len(config) == 1 {
		cfg := config[0]
		s.token = cfg.Token
		s.getToken = cfg.GetToken
		s.data = cfg.Data
		s.positioned = cfg.Positioned
		s.recoverable = cfg.Recoverable
		s.joinLeave = cfg.JoinLeave
		s.deltaType = cfg.Delta
		s.tagsFilter = cfg.TagsFilter
		s.getState = cfg.GetState
		if cfg.Since != nil {
			s.recover = true
			s.stateLoaded = true
			s.offset = cfg.Since.Offset
			s.epoch = cfg.Since.Epoch
		}
	}
	return s
}

// Subscription represents client subscription to channel. DO NOT initialize this struct
// directly, instead use Client.NewSubscription method to create channel subscriptions.
type Subscription struct {
	futureID uint64 // Keep atomic on top!

	mu         sync.RWMutex
	centrifuge *Client

	// Channel for a subscription.
	Channel string

	state SubState

	events  *subscriptionEventHub
	offset  uint64
	epoch   string
	recover bool
	// Since or GetState gave a position: GetState isn't called until the server
	// refuses to recover from it.
	stateLoaded bool
	subFutures  map[uint64]subFuture
	data        []byte

	positioned  bool
	recoverable bool
	joinLeave   bool

	token    string
	getToken func(SubscriptionTokenEvent) (string, error)
	getState func(SubscriptionGetStateEvent) (StreamPosition, error)

	resubscribeAttempts int
	resubscribeStrategy reconnectStrategy

	resubscribeTimer *time.Timer
	refreshTimer     *time.Timer

	deltaType       DeltaType
	deltaNegotiated bool
	prevData        []byte

	// tagsFilter is the server-side publication tags filter (nil if unset).
	// Guarded by mu.
	tagsFilter *FilterNode

	// pushID is the numeric channel ID assigned by the server when channel
	// compaction is negotiated. Pushes then carry this ID instead of the
	// channel name. Guarded by mu.
	pushID int64

	inflight atomic.Bool

	// subscribeAttempt changes when the subscription moves to unsubscribed, so
	// the reply to a subscribe sent before that is recognized as outdated.
	// Guarded by mu.
	subscribeAttempt uint64

	// invalidations changes on each state invalidation, so a GetToken or
	// GetState result obtained before it is discarded. Guarded by mu.
	invalidations uint64

	// subscribedSession changes each time the subscription becomes subscribed,
	// so a token refresh started in an earlier subscribed session stops.
	// Guarded by mu.
	subscribedSession uint64
}

func (s *Subscription) State() SubState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

type subFuture struct {
	fn      func(error)
	closeCh chan struct{}
}

func newSubFuture(fn func(error)) subFuture {
	return subFuture{fn: fn, closeCh: make(chan struct{})}
}

func (s *Subscription) nextFutureID() uint64 {
	return atomic.AddUint64(&s.futureID, 1)
}

// Lock must be held outside. Each future runs on its own goroutine, as in
// onSubscribe: it goes on with a client call, which takes the client lock, and
// Close takes the client lock before subscription locks.
func (s *Subscription) resolveSubFutures(err error) {
	for _, fut := range s.subFutures {
		go fut.fn(err)
		close(fut.closeCh)
	}
	s.subFutures = make(map[uint64]subFuture)
}

// Publish allows publishing data to the subscription channel.
func (s *Subscription) Publish(ctx context.Context, data []byte) (PublishResult, error) {
	s.mu.Lock()
	if s.state == SubStateUnsubscribed {
		s.mu.Unlock()
		return PublishResult{}, ErrSubscriptionUnsubscribed
	}
	s.mu.Unlock()

	resCh := make(chan PublishResult, 1)
	errCh := make(chan error, 1)
	s.publish(ctx, data, func(result PublishResult, err error) {
		resCh <- result
		errCh <- err
	})
	select {
	case <-ctx.Done():
		return PublishResult{}, ctx.Err()
	case res := <-resCh:
		return res, <-errCh
	}
}

type HistoryOptions struct {
	Limit   int32
	Since   *StreamPosition
	Reverse bool
}

type HistoryOption func(options *HistoryOptions)

func WithHistorySince(sp *StreamPosition) HistoryOption {
	return func(options *HistoryOptions) {
		options.Since = sp
	}
}

func WithHistoryLimit(limit int32) HistoryOption {
	return func(options *HistoryOptions) {
		options.Limit = limit
	}
}

func WithHistoryReverse(reverse bool) HistoryOption {
	return func(options *HistoryOptions) {
		options.Reverse = reverse
	}
}

// History allows extracting channel history. By default, it returns current stream top
// position without publications. Use WithHistoryLimit with a value > 0 to make this func
// to return publications.
func (s *Subscription) History(ctx context.Context, opts ...HistoryOption) (HistoryResult, error) {
	historyOpts := &HistoryOptions{}
	for _, opt := range opts {
		opt(historyOpts)
	}
	s.mu.Lock()
	if s.state == SubStateUnsubscribed {
		s.mu.Unlock()
		return HistoryResult{}, ErrSubscriptionUnsubscribed
	}
	s.mu.Unlock()

	resCh := make(chan HistoryResult, 1)
	errCh := make(chan error, 1)
	s.history(ctx, *historyOpts, func(result HistoryResult, err error) {
		resCh <- result
		errCh <- err
	})
	select {
	case <-ctx.Done():
		return HistoryResult{}, ctx.Err()
	case res := <-resCh:
		return res, <-errCh
	}
}

// Presence allows extracting channel presence.
func (s *Subscription) Presence(ctx context.Context) (PresenceResult, error) {
	s.mu.Lock()
	if s.state == SubStateUnsubscribed {
		s.mu.Unlock()
		return PresenceResult{}, ErrSubscriptionUnsubscribed
	}
	s.mu.Unlock()

	resCh := make(chan PresenceResult, 1)
	errCh := make(chan error, 1)
	s.presence(ctx, func(result PresenceResult, err error) {
		resCh <- result
		errCh <- err
	})
	select {
	case <-ctx.Done():
		return PresenceResult{}, ctx.Err()
	case res := <-resCh:
		return res, <-errCh
	}
}

// PresenceStats allows extracting channel presence stats.
func (s *Subscription) PresenceStats(ctx context.Context) (PresenceStatsResult, error) {
	s.mu.Lock()
	if s.state == SubStateUnsubscribed {
		s.mu.Unlock()
		return PresenceStatsResult{}, ErrSubscriptionUnsubscribed
	}
	s.mu.Unlock()

	resCh := make(chan PresenceStatsResult, 1)
	errCh := make(chan error, 1)
	s.presenceStats(ctx, func(result PresenceStatsResult, err error) {
		resCh <- result
		errCh <- err
	})
	select {
	case <-ctx.Done():
		return PresenceStatsResult{}, ctx.Err()
	case res := <-resCh:
		return res, <-errCh
	}
}

func (s *Subscription) onSubscribe(fn func(err error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case SubStateSubscribed:
		go fn(nil)
	case SubStateUnsubscribed:
		go fn(ErrSubscriptionUnsubscribed)
	default:
		id := s.nextFutureID()
		fut := newSubFuture(fn)
		s.subFutures[id] = fut
		go func() {
			select {
			case <-fut.closeCh:
			case <-time.After(s.centrifuge.config.ReadTimeout):
				s.mu.Lock()
				defer s.mu.Unlock()
				fut, ok := s.subFutures[id]
				if !ok {
					return
				}
				delete(s.subFutures, id)
				fut.fn(ErrTimeout)
			}
		}()
	}
}

func (s *Subscription) publish(ctx context.Context, data []byte, fn func(PublishResult, error)) {
	s.onSubscribe(func(err error) {
		select {
		case <-ctx.Done():
			fn(PublishResult{}, ctx.Err())
			return
		default:
		}
		if err != nil {
			fn(PublishResult{}, err)
			return
		}
		s.centrifuge.publish(ctx, s.Channel, data, fn)
	})
}

func (s *Subscription) history(ctx context.Context, opts HistoryOptions, fn func(HistoryResult, error)) {
	s.onSubscribe(func(err error) {
		select {
		case <-ctx.Done():
			fn(HistoryResult{}, ctx.Err())
			return
		default:
		}
		if err != nil {
			fn(HistoryResult{}, err)
			return
		}
		s.centrifuge.history(ctx, s.Channel, opts, fn)
	})
}

func (s *Subscription) presence(ctx context.Context, fn func(PresenceResult, error)) {
	s.onSubscribe(func(err error) {
		select {
		case <-ctx.Done():
			fn(PresenceResult{}, ctx.Err())
			return
		default:
		}
		if err != nil {
			fn(PresenceResult{}, err)
			return
		}
		s.centrifuge.presence(ctx, s.Channel, fn)
	})
}

func (s *Subscription) presenceStats(ctx context.Context, fn func(PresenceStatsResult, error)) {
	s.onSubscribe(func(err error) {
		select {
		case <-ctx.Done():
			fn(PresenceStatsResult{}, ctx.Err())
			return
		default:
		}
		if err != nil {
			fn(PresenceStatsResult{}, err)
			return
		}
		s.centrifuge.presenceStats(ctx, s.Channel, fn)
	})
}

// Unsubscribe allows unsubscribing from channel.
func (s *Subscription) Unsubscribe() error {
	if s.centrifuge.isClosed() {
		return ErrClientClosed
	}
	s.unsubscribe(unsubscribedUnsubscribeCalled, "unsubscribe called", true)
	return nil
}

func (s *Subscription) unsubscribe(code uint32, reason string, sendUnsubscribe bool) {
	s.mu.Lock()
	if sendUnsubscribe && s.state != SubStateUnsubscribed {
		s.sendUnsubscribeLocked()
	}
	s.moveToUnsubscribedLocked(code, reason, ErrSubscriptionUnsubscribed)
}

// sendUnsubscribeLocked removes the subscription on the server. The command is
// written while the lock is held, before the subscription is seen as
// unsubscribed: a Subscribe right after, from another goroutine or an
// OnUnsubscribed handler, then sends its subscribe after it, instead of before
// it, which the server rejects with 105 (already subscribed). When the
// unsubscribe fails the client reconnects, so the server doesn't keep a
// subscription the client left. That only concerns the connection the command
// was sent on: the error can be handled when a newer one is already up. Lock
// must be held outside.
func (s *Subscription) sendUnsubscribeLocked() {
	if !s.centrifuge.connected.Load() {
		return
	}
	s.centrifuge.transportMu.RLock()
	t := s.centrifuge.transport
	s.centrifuge.transportMu.RUnlock()
	if t == nil {
		return
	}
	s.centrifuge.sendUnsubscribe(t, s.Channel, func(_ UnsubscribeResult, err error) {
		// With ErrClientDisconnected the connection has ended already, maybe with
		// a code that says to stop.
		if err != nil && !errors.Is(err, ErrClientDisconnected) {
			go s.centrifuge.handleTransportDisconnect(t, &disconnect{Code: connectingUnsubscribeError, Reason: "unsubscribe error", Reconnect: true})
		}
	})
}

// SetTagsFilter sets the server-side publication tags filter. It is applied on
// the next subscribe attempt, not the current one. Pass nil to clear it. Cannot
// be combined with delta compression. Build with the Filter* helpers.
func (s *Subscription) SetTagsFilter(tagsFilter *FilterNode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tagsFilter != nil && s.deltaType != DeltaTypeNone {
		return errors.New("cannot use delta and tags filter together")
	}
	s.tagsFilter = tagsFilter
	return nil
}

// Subscribe allows initiating subscription process.
func (s *Subscription) Subscribe() error {
	c := s.centrifuge
	// The state changes in the lock hold of the checks: Close unsubscribes the
	// subscriptions it finds, this one must not become subscribing after that.
	c.mu.RLock()
	if c.state == StateClosed {
		c.mu.RUnlock()
		return ErrClientClosed
	}
	// Pushes and resubscribes reach a Subscription through the client's
	// registry: a removed one would report subscribed and receive nothing.
	if c.subs[s.Channel] != s {
		c.mu.RUnlock()
		return errors.New("subscription was removed from the client")
	}
	s.mu.Lock()
	if s.state == SubStateSubscribed || s.state == SubStateSubscribing {
		s.mu.Unlock()
		c.mu.RUnlock()
		return nil
	}
	s.state = SubStateSubscribing
	s.queueSubscribingLocked(subscribingSubscribeCalled, "subscribe called")
	s.mu.Unlock()
	c.mu.RUnlock()

	if !s.centrifuge.isConnected() {
		return nil
	}
	s.resubscribe()
	return nil
}

func (s *Subscription) moveToUnsubscribed(code uint32, reason string) {
	s.mu.Lock()
	s.moveToUnsubscribedLocked(code, reason, ErrSubscriptionUnsubscribed)
}

// moveToUnsubscribedLocked is moveToUnsubscribed for a caller holding the lock,
// so that it can check the subscription in the same lock hold. Calls waiting
// for the subscription fail with futuresErr. It releases the lock.
func (s *Subscription) moveToUnsubscribedLocked(code uint32, reason string, futuresErr error) {
	s.subscribeAttempt++
	s.resubscribeAttempts = 0
	if s.resubscribeTimer != nil {
		s.resubscribeTimer.Stop()
	}
	if s.refreshTimer != nil {
		s.refreshTimer.Stop()
	}

	needEvent := s.state != SubStateUnsubscribed
	// Calls waiting for the subscription (Publish, History, ...) fail now
	// instead of at their timeout.
	s.resolveSubFutures(futuresErr)
	s.state = SubStateUnsubscribed
	// Channel compaction ID is no longer valid once unsubscribed. Cleared under
	// s.mu, atomically with the state transition (see moveToSubscribed).
	if s.pushID != 0 {
		s.centrifuge.updateSubscriptionPushID(s, s.pushID, 0)
		s.pushID = 0
	}
	if needEvent && s.events != nil && s.events.onUnsubscribe != nil {
		handler := s.events.onUnsubscribe
		s.centrifuge.queueEvent(func() {
			handler(UnsubscribedEvent{
				Code:   code,
				Reason: reason,
			})
		})
	}
	s.mu.Unlock()
}

func (s *Subscription) moveToSubscribing(code uint32, reason string) {
	s.mu.Lock()
	s.moveToSubscribingLocked(code, reason)
	s.mu.Unlock()
}

// moveToSubscribingLocked moves the subscription to subscribing unless it's
// unsubscribed, and queues the subscribing event when it wasn't subscribing.
// s.mu must be held.
func (s *Subscription) moveToSubscribingLocked(code uint32, reason string) {
	if s.state == SubStateUnsubscribed {
		// Unsubscribe was called after the teardown or the server push that led
		// here started: the subscription stays unsubscribed.
		return
	}
	s.resubscribeAttempts = 0
	if s.resubscribeTimer != nil {
		s.resubscribeTimer.Stop()
	}
	if s.refreshTimer != nil {
		s.refreshTimer.Stop()
	}
	needEvent := s.state != SubStateSubscribing
	s.state = SubStateSubscribing
	if needEvent {
		s.queueSubscribingLocked(code, reason)
	}
}

// queueSubscribingLocked queues the subscribing event, in the lock hold of the
// change to subscribing (see Client.queueEvent).
func (s *Subscription) queueSubscribingLocked(code uint32, reason string) {
	if s.events != nil && s.events.onSubscribing != nil {
		handler := s.events.onSubscribing
		s.centrifuge.queueEvent(func() {
			handler(SubscribingEvent{
				Code:   code,
				Reason: reason,
			})
		})
	}
}

func (s *Subscription) moveToSubscribed(res *protocol.SubscribeResult, connGeneration int64, attempt uint64) {
	s.mu.Lock()
	if s.state != SubStateSubscribing {
		s.mu.Unlock()
		return
	}
	if s.subscribeAttempt != attempt {
		// Unsubscribe was called after this subscribe was sent, then Subscribe
		// again: the unsubscribe that followed removed this subscription on the
		// server, so the reply is outdated. The new Subscribe skipped sending
		// while this subscribe was in flight: send it now.
		s.mu.Unlock()
		s.resubscribe()
		return
	}
	// Stale-reply guard: the client left the connected session this reply
	// belongs to (transport closed / no ping / disconnect) after the reply
	// arrived but before it was processed. Applying it would flip the
	// subscription to Subscribed while the client is reconnecting, and the
	// post-reconnect resubscribe sweep would then skip it — stranding the
	// subscription without a server-side counterpart. The generation is bumped
	// in clearConnectedState before subscriptions are moved to subscribing, so
	// observing a matching generation here guarantees the teardown has not
	// started touching subscription state yet. Schedule a retry ourselves:
	// the resubscribe-on-connect sweep may have already run and skipped this
	// subscription while the reply was still inflight.
	if connGeneration != s.centrifuge.connGeneration.Load() {
		s.scheduleResubscribe()
		s.mu.Unlock()
		return
	}
	// Apply deltas of recovered publications here, on the reader goroutine and
	// before the state changes: a broken delta stops the client before the
	// subscription looks subscribed, and the events below run on the callback
	// queue, where reporting the error would wait for itself.
	s.deltaNegotiated = res.Delta
	recoveredEvents := make([]PublicationEvent, 0, len(res.Publications))
	for _, pub := range res.Publications {
		publicationEvent, err := s.applyDeltaLocked(pub, PublicationEvent{Publication: pubFromProto(pub)})
		if err != nil {
			s.mu.Unlock()
			s.deltaFailed(pub.Offset, err)
			return
		}
		recoveredEvents = append(recoveredEvents, publicationEvent)
	}
	s.state = SubStateSubscribed
	s.subscribedSession++
	subscribedSession := s.subscribedSession
	if res.Expires {
		s.scheduleSubRefresh(res.Ttl)
	}
	if res.Recoverable {
		s.recover = true
	} else {
		// The channel has no recovery: don't ask for it again, or every
		// resubscribe would report a failed one.
		s.recover = false
	}
	s.resubscribeAttempts = 0
	if s.resubscribeTimer != nil {
		s.resubscribeTimer.Stop()
	}
	s.resolveSubFutures(nil)
	// A reply with neither an offset nor an epoch has no position: the server
	// knows no stream of the channel (e.g. its broker answered from a replica
	// that lags behind). Keep the position already known then — dropping it
	// would start the next recovery at the beginning of the stream, with the
	// server's epoch check skipped.
	if res.Offset > 0 || res.Epoch != "" {
		s.offset = res.Offset
		s.epoch = res.Epoch
	}
	// Channel compaction: register the numeric channel ID assigned by the
	// server (0 when not negotiated — also clears a stale ID from a previous
	// subscribe session). Always re-registers even when the ID is unchanged:
	// the registry is dropped on teardown and on reconnect the server commonly
	// assigns the same ID again. Done under s.mu, atomically with the state
	// transition, so a concurrent unsubscribe either prevents the registration
	// or runs its own clear strictly after it.
	oldPushID := s.pushID
	s.pushID = res.Id
	s.centrifuge.updateSubscriptionPushID(s, oldPushID, res.Id)

	// The events are queued in this lock hold, then waited for without it (see
	// Client.queueEvent).
	var last chan struct{}
	if s.events != nil && s.events.onSubscribed != nil {
		handler := s.events.onSubscribed
		ev := SubscribedEvent{
			Data:          res.GetData(),
			Recovered:     res.GetRecovered(),
			WasRecovering: res.GetWasRecovering(),
			Recoverable:   res.GetRecoverable(),
			Positioned:    res.GetPositioned(),
		}
		if ev.Positioned || ev.Recoverable {
			ev.StreamPosition = &StreamPosition{
				Epoch:  res.GetEpoch(),
				Offset: res.GetOffset(),
			}
		}
		last = s.centrifuge.queueEvent(func() {
			handler(ev)
		})
	}

	if len(res.Publications) > 0 {
		last = s.centrifuge.queueEvent(func() {
			pubs := res.Publications
			for i := 0; i < len(pubs); i++ {
				pub := res.Publications[i]
				s.mu.Lock()
				// A newer subscribed session (e.g. after a reconnect while a handler
				// ran) recovers these publications itself: delivering them here
				// would duplicate them and move its position back.
				if s.state != SubStateSubscribed || s.subscribedSession != subscribedSession {
					s.mu.Unlock()
					return
				}
				if pub.Offset > 0 {
					s.offset = pub.Offset
					if pub.Epoch != "" {
						s.epoch = pub.Epoch
					}
				}
				publicationEvent := recoveredEvents[i]
				s.mu.Unlock()
				var handler PublicationHandler
				if s.events != nil && s.events.onPublication != nil {
					handler = s.events.onPublication
				}
				if handler != nil {
					handler(publicationEvent)
				}
			}
		})
	}
	s.mu.Unlock()
	s.centrifuge.waitEvent(last)
}

// applyDeltaLocked decodes a publication of a subscription with negotiated
// delta and keeps its data as the base for the next delta. An error means the
// delta chain is broken, see deltaFailed.
func (s *Subscription) applyDeltaLocked(pub *protocol.Publication, event PublicationEvent) (PublicationEvent, error) {
	if !s.deltaNegotiated {
		if pub.Delta {
			// Delta data has no base without negotiated delta, and must not be
			// delivered as publication data.
			return event, errors.New("delta publication without negotiated delta")
		}
		return event, nil
	}
	if pub.Delta && s.prevData == nil {
		// The server sends a delta only after the full publication it is based
		// on: this one can't be decoded.
		return event, errors.New("delta publication without a base")
	}
	if s.centrifuge.protocolType == protocol.TypeJSON {
		if pub.Delta {
			// pub.Data is JSON string delta, let's decode to []byte and apply it to prevData.
			var delta string
			err := json.Unmarshal(pub.Data, &delta)
			if err != nil {
				return event, err
			}
			newData, err := fdelta.Apply(s.prevData, []byte(delta))
			if err != nil {
				return event, err
			}
			event.Data = newData
			s.prevData = newData
		} else {
			// pub.Data is JSON string, let's decode to []byte and keep as prevData.
			var data string
			err := json.Unmarshal(pub.Data, &data)
			if err != nil {
				return event, err
			}
			s.prevData = []byte(data)
			event.Data = s.prevData
		}
	} else {
		if pub.Delta {
			newData, err := fdelta.Apply(s.prevData, pub.Data)
			if err != nil {
				return event, err
			}
			event.Data = newData
			s.prevData = newData
		} else {
			s.prevData = pub.Data
		}
	}
	return event, nil
}

// deltaFailed stops the client when a publication's delta can't be applied:
// the error is reported with the channel and offset, and the client
// disconnects with a bad protocol code without reconnecting, since the
// application would otherwise get wrong data. Called on the reader goroutine
// without locks held.
func (s *Subscription) deltaFailed(offset uint64, err error) {
	s.centrifuge.handleError(DeltaError{Channel: s.Channel, Offset: offset, Err: err})
	s.centrifuge.moveToDisconnected(disconnectBadProtocol, "delta error")
}

// Lock must be held outside.
func (s *Subscription) scheduleResubscribe() {
	if s.resubscribeTimer != nil {
		if s.centrifuge.logLevelEnabled(LogLevelDebug) {
			s.centrifuge.log(LogLevelDebug, "stopping previous resubscribe timer", map[string]string{
				"channel": s.Channel,
			})
		}
		s.resubscribeTimer.Stop()
		s.resubscribeTimer = nil
	}
	delay := s.resubscribeStrategy.timeBeforeNextAttempt(s.resubscribeAttempts)
	s.resubscribeAttempts++
	s.resubscribeTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		if s.state != SubStateSubscribing {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.resubscribe()
	})
}

// subscribeError handles the failure of the given subscribe attempt. Each state
// change happens in the same lock hold as the check that the attempt is still
// current: after an Unsubscribe and Subscribe the error is outdated and a new
// subscribe is sent instead (see moveToSubscribed).
// noConnGeneration marks a subscribe error not tied to a connection (e.g. a
// GetToken failure).
const noConnGeneration int64 = -1

func (s *Subscription) subscribeError(err error, attempt uint64, connGeneration int64) {
	if !s.lockCurrentSubscribe(attempt, connGeneration) {
		return
	}
	s.mu.Unlock()

	if errors.Is(err, ErrTimeout) {
		go s.centrifuge.handleDisconnect(&disconnect{Code: connectingSubscribeTimeout, Reason: "subscribe timeout", Reconnect: true})
		return
	}

	var serverError *Error
	isServerError := errors.As(err, &serverError)
	if isServerError && serverError.Code == errorCodeUnrecoverablePosition && s.getState != nil {
		// Unrecoverable position with GetState: reset position so the next
		// subscribe attempt calls GetState to reload app state from scratch.
		if !s.lockCurrentSubscribe(attempt, connGeneration) {
			return
		}
		s.recover = false
		s.stateLoaded = false
		s.offset = 0
		s.epoch = ""
		s.prevData = nil
		s.scheduleResubscribe()
		s.mu.Unlock()
		return
	}

	s.emitError(SubscriptionSubscribeError{Err: err})

	// The connection the subscribe was sent on may have ended while OnError
	// ran, and a subscribe on the new connection may be in flight: an error of
	// the ended connection must not unsubscribe it.
	if !s.lockCurrentSubscribe(attempt, connGeneration) {
		return
	}
	if isServerError && serverError.Code != 109 && !serverError.Temporary {
		s.moveToUnsubscribedLocked(serverError.Code, serverError.Message, err)
		return
	}
	if isServerError && serverError.Code == 109 { // Token expired.
		s.token = ""
	}
	s.scheduleResubscribe()
	s.mu.Unlock()
}

// lockCurrentAttempt locks the subscription and reports whether it is still
// subscribing with the given attempt, keeping the lock only then. An outdated
// attempt (Unsubscribe and Subscribe were called since) is followed by a new
// subscribe.
func (s *Subscription) lockCurrentAttempt(attempt uint64) bool {
	s.mu.Lock()
	if s.state == SubStateSubscribing && s.subscribeAttempt == attempt {
		return true
	}
	outdated := s.state == SubStateSubscribing
	s.mu.Unlock()
	if outdated {
		s.resubscribe()
	}
	return false
}

// lockCurrentSubscribe is lockCurrentAttempt that also requires the connected
// session the subscribe was sent in (noConnGeneration: not tied to one) to be
// the current one. An error of an ended session is outdated: the subscription
// resubscribes, which does nothing while a newer subscribe is in flight.
func (s *Subscription) lockCurrentSubscribe(attempt uint64, connGeneration int64) bool {
	if connGeneration == noConnGeneration {
		return s.lockCurrentAttempt(attempt)
	}
	s.mu.Lock()
	if s.state == SubStateSubscribing && s.subscribeAttempt == attempt && s.centrifuge.connGeneration.Load() == connGeneration {
		return true
	}
	outdated := s.state == SubStateSubscribing
	s.mu.Unlock()
	if outdated {
		s.resubscribe()
	}
	return false
}

// Lock must be held outside.
func (s *Subscription) emitError(err error) {
	if s.events != nil && s.events.onError != nil {
		handler := s.events.onError
		s.centrifuge.runHandlerSync(func() {
			handler(SubscriptionErrorEvent{Error: err})
		})
	}
}

func (s *Subscription) handlePublication(generation int64, pub *protocol.Publication) {
	s.mu.Lock()
	if s.state != SubStateSubscribed || s.centrifuge.connGeneration.Load() != generation {
		s.mu.Unlock()
		return
	}
	publicationEvent, err := s.applyDeltaLocked(pub, PublicationEvent{Publication: pubFromProto(pub)})
	if err != nil {
		s.mu.Unlock()
		s.deltaFailed(pub.Offset, err)
		return
	}
	if pub.Offset > 0 {
		s.offset = pub.Offset
		// A subscribe reply has no epoch when the channel had no stream (e.g. its
		// broker answered from a replica that lags behind): the server then sends
		// the epoch with the channel's first publication, always together with the
		// offset it belongs to.
		if pub.Epoch != "" {
			s.epoch = pub.Epoch
		}
	}
	// Queued in this lock hold, so it can't come after the event of a later
	// change (see Client.queueEvent).
	var done chan struct{}
	if s.events != nil && s.events.onPublication != nil {
		handler := s.events.onPublication
		done = s.centrifuge.queueData(func() {
			handler(publicationEvent)
		})
	}
	s.mu.Unlock()
	s.centrifuge.waitEvent(done)
}

func (s *Subscription) handleJoin(generation int64, info *protocol.ClientInfo) {
	s.mu.Lock()
	if s.state != SubStateSubscribed || s.centrifuge.connGeneration.Load() != generation {
		s.mu.Unlock()
		return
	}
	var done chan struct{}
	if s.events != nil && s.events.onJoin != nil {
		handler := s.events.onJoin
		done = s.centrifuge.queueData(func() {
			handler(JoinEvent{ClientInfo: infoFromProto(info)})
		})
	}
	s.mu.Unlock()
	s.centrifuge.waitEvent(done)
}

func (s *Subscription) handleLeave(generation int64, info *protocol.ClientInfo) {
	s.mu.Lock()
	if s.state != SubStateSubscribed || s.centrifuge.connGeneration.Load() != generation {
		s.mu.Unlock()
		return
	}
	var done chan struct{}
	if s.events != nil && s.events.onLeave != nil {
		handler := s.events.onLeave
		done = s.centrifuge.queueData(func() {
			handler(LeaveEvent{ClientInfo: infoFromProto(info)})
		})
	}
	s.mu.Unlock()
	s.centrifuge.waitEvent(done)
}

func (s *Subscription) handleUnsubscribe(generation int64, unsubscribe *protocol.Unsubscribe) {
	s.mu.Lock()
	if s.centrifuge.connGeneration.Load() != generation {
		// Sent on an earlier connection: this one has its own subscription.
		s.mu.Unlock()
		return
	}
	if s.state != SubStateSubscribed && unsubscribe.Code != unsubscribedStateInvalidated {
		// It ends an earlier subscription: the server unsubscribes only after it
		// replied to the subscribe. Unsubscribe, maybe followed by Subscribe, was
		// called before the push arrived, and the last call wins. An invalidated
		// state still counts: a token being fetched may be the invalid one.
		s.mu.Unlock()
		return
	}
	if unsubscribe.Code < 2500 {
		s.moveToUnsubscribedLocked(unsubscribe.Code, unsubscribe.Reason, ErrSubscriptionUnsubscribed)
		return
	}
	if unsubscribe.Code == unsubscribedStateInvalidated {
		// State invalidated: drop the subscription token and cached state so
		// the resubscribe below obtains a fresh token and re-syncs.
		s.invalidateStateLocked()
	}
	s.moveToSubscribingLocked(unsubscribe.Code, unsubscribe.Reason)
	s.mu.Unlock()
	s.resubscribe()
}

// invalidateState resets cached subscription state on "state invalidated"
// (unsubscribe code 2502 or connection disconnect code 3014) so the resubscribe
// re-syncs. With GetToken set it clears the subscription token, so the next
// subscribe fetches a fresh one; a token without GetToken is kept, and the
// server rejects it if it's no longer valid. It clears the fossil delta base (a
// stale base would corrupt decoding of the first publication after resubscribe)
// and the channel-compaction ID mapping. The recovery position is reset to a
// sentinel epoch the server can never match (offset 0); the recover flag is left
// untouched. So for a recoverable subscription the resubscribe reply reports
// WasRecovering=true, Recovered=false — letting the app reload via its existing
// recovery-failure path rather than looking like a brand-new first subscribe —
// while a non-recoverable subscription simply resubscribes (the sentinel is not
// sent). The real epoch/offset are adopted from the subscribe reply.
//
// TODO: when map / shared-poll subscription types are added (as in centrifuge-js),
// reset their cached buffers and restart them from scratch here instead.
func (s *Subscription) invalidateState() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidateStateLocked()
}

func (s *Subscription) invalidateStateLocked() {
	if s.pushID != 0 {
		s.centrifuge.updateSubscriptionPushID(s, s.pushID, 0)
		s.pushID = 0
	}
	if s.getToken != nil {
		s.token = ""
	}
	s.invalidations++
	// Only for a subscription with a position: a reply without one keeps what is
	// stored, and the sentinel would report a loss that didn't happen. A reply
	// without recovery clears the recover flag, but leaves the position.
	if s.recover || s.stateLoaded || s.offset > 0 || s.epoch != "" {
		s.epoch = stateInvalidatedEpoch
	}
	s.offset = 0
	s.prevData = nil
}

func (s *Subscription) resubscribe() {
	s.mu.Lock()
	if s.state != SubStateSubscribing {
		s.mu.Unlock()
		return
	}
	if s.inflight.Load() {
		s.mu.Unlock()
		if s.centrifuge.logLevelEnabled(LogLevelDebug) {
			s.centrifuge.log(LogLevelDebug, "avoid subscribe since inflight", map[string]string{
				"channel": s.Channel,
			})
		}
		return
	}
	if !s.centrifuge.connected.Load() {
		// E.g. a resubscribe timer firing while the client is disconnected or
		// connecting: the connect resubscribes, so don't call GetState or
		// GetToken for a subscribe that can't be sent yet (a token fetched now
		// could expire before it is used).
		s.mu.Unlock()
		return
	}
	// GetState: ask the app for its current state position. Only called when
	// we don't have a saved position (first subscribe or after a position
	// reset due to unrecoverable position error 112). On normal reconnects
	// with a valid saved position we skip GetState and let the server try
	// recovery — GetState is only called again if recovery fails.
	needGetState := s.getState != nil && !s.stateLoaded
	needToken := s.token == "" && s.getToken != nil
	s.inflight.Store(true)
	s.mu.Unlock()

	if needGetState {
		// Run GetState on its own goroutine: resubscribe may be entered with
		// the client mutex held (on connect), and the user callback can be
		// slow (database read) or call client methods. inflight stays true
		// while GetState is running — concurrent resubscribe attempts skip.
		go s.getStateAndResubscribe()
		return
	}
	if needToken {
		// GetToken runs on its own goroutine for the same reasons. Its failure
		// is also reported through event handlers, which take the client mutex.
		go s.continueResubscribe(true)
		return
	}
	s.continueResubscribe(false)
}

func (s *Subscription) getStateAndResubscribe() {
	s.mu.Lock()
	attempt, invalidations := s.subscribeAttempt, s.invalidations
	s.mu.Unlock()
	sp, err := s.getState(SubscriptionGetStateEvent{Channel: s.Channel})
	s.mu.Lock()
	if s.state != SubStateSubscribing {
		s.inflight.Store(false)
		s.mu.Unlock()
		return
	}
	if s.subscribeAttempt != attempt || s.invalidations != invalidations {
		// Unsubscribe and Subscribe, or a state invalidation, happened while
		// GetState ran: its result is outdated, ask again.
		s.inflight.Store(false)
		s.mu.Unlock()
		s.resubscribe()
		return
	}
	if err != nil {
		s.inflight.Store(false)
		s.mu.Unlock()
		s.emitError(SubscriptionGetStateError{Err: err})
		if s.lockCurrentAttempt(attempt) {
			s.scheduleResubscribe()
			s.mu.Unlock()
		}
		return
	}
	s.recover = true
	s.stateLoaded = true
	s.offset = sp.Offset
	s.epoch = sp.Epoch
	s.mu.Unlock()
	s.continueResubscribe(true)
}

// continueResubscribe is the part of the subscribe flow after the optional
// GetState step: token retrieval and sending the subscribe command. Called
// with inflight already set to true. async means it runs on its own
// goroutine, the only place where GetToken may be called.
func (s *Subscription) continueResubscribe(async bool) {
	s.mu.Lock()
	token := s.token
	attempt, invalidations := s.subscribeAttempt, s.invalidations
	s.mu.Unlock()

	if token == "" && s.getToken != nil {
		if !async {
			// The token was cleared (e.g. by state invalidation) after
			// resubscribe checked it.
			go s.continueResubscribe(true)
			return
		}
		var err error
		token, err = s.getSubscriptionToken(s.Channel)
		s.mu.Lock()
		if s.state != SubStateSubscribing {
			s.inflight.Store(false)
			s.mu.Unlock()
			return
		}
		if s.subscribeAttempt != attempt || s.invalidations != invalidations {
			// Unsubscribe and Subscribe, or a state invalidation, happened while
			// GetToken ran: its result is outdated, ask again.
			s.inflight.Store(false)
			s.mu.Unlock()
			s.resubscribe()
			return
		}
		if err != nil {
			s.inflight.Store(false)
			if errors.Is(err, ErrUnauthorized) {
				s.moveToUnsubscribedLocked(unsubscribedUnauthorized, "unauthorized", ErrSubscriptionUnsubscribed)
				return
			}
			s.mu.Unlock()
			s.subscribeError(err, attempt, noConnGeneration)
			return
		}
		if token == "" {
			s.inflight.Store(false)
			s.moveToUnsubscribedLocked(unsubscribedUnauthorized, "unauthorized", ErrSubscriptionUnsubscribed)
			return
		}
		s.token = token
		s.mu.Unlock()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != SubStateSubscribing {
		s.inflight.Store(false)
		return
	}
	if s.subscribeAttempt != attempt || s.invalidations != invalidations {
		// Changed since this subscribe started, e.g. a state invalidation
		// cleared the token: start over.
		s.inflight.Store(false)
		go s.resubscribe()
		return
	}
	if !s.centrifuge.connected.Load() {
		// E.g. a resubscribe timer, or a GetToken or GetState that spanned a
		// reconnect. Sent while the client connects, the subscribe isn't undone
		// by an Unsubscribe meanwhile, and its request isn't failed if that
		// connect fails. The connect resubscribes what is still subscribing.
		s.inflight.Store(false)
		return
	}

	var isRecover bool
	var sp StreamPosition
	if s.recover {
		isRecover = true
		sp.Offset = s.offset
		sp.Epoch = s.epoch
	}

	// Always offer channel compaction: when the server supports and allows it,
	// the subscribe result carries a numeric channel ID and subsequent pushes
	// use that ID instead of the string channel name.
	flag := subscriptionFlagChannelCompaction
	if s.getState != nil {
		// Ask the server to reject the subscribe with error 112 when recovery
		// from the provided position is impossible, instead of returning
		// recovered=false — so we can call GetState again to reload state.
		flag |= subscriptionFlagRejectUnrecovered
	}

	// Capture the connection generation as close to the send as possible: the
	// reply is only applied if the client is still in the same connected
	// session when it is processed (see moveToSubscribed). A teardown sneaking
	// between this capture and the send only causes a benign discard-and-retry
	// of an otherwise valid reply.
	connGeneration := s.centrifuge.connGeneration.Load()

	err := s.centrifuge.sendSubscribe(s.Channel, s.data, isRecover, sp, token, s.positioned, s.recoverable, s.joinLeave, s.deltaType, s.tagsFilter, flag, func(res *protocol.SubscribeResult, err error) {
		s.inflight.Store(false)
		if err != nil {
			s.subscribeError(err, attempt, connGeneration)
			return
		}
		s.moveToSubscribed(res, connGeneration, attempt)
	})
	if err != nil {
		s.inflight.Store(false)
		s.scheduleResubscribe()
	}
}

func (s *Subscription) getSubscriptionToken(channel string) (string, error) {
	handler := s.getToken
	if handler != nil {
		ev := SubscriptionTokenEvent{
			Channel: channel,
		}
		return handler(ev)
	}
	return "", errors.New("GetToken must be set to get subscription token")
}

// scheduleSubRefresh arms the token refresh for the current subscribed session,
// replacing a refresh armed before. Lock must be held outside.
func (s *Subscription) scheduleSubRefresh(ttl uint32) {
	if s.state != SubStateSubscribed {
		return
	}
	if s.refreshTimer != nil {
		s.refreshTimer.Stop()
	}
	session := s.subscribedSession
	// A ttl of 0 (the token expires in the current second) must not make
	// refreshes run in a loop.
	if ttl == 0 {
		ttl = 1
	}
	s.refreshTimer = time.AfterFunc(time.Duration(ttl)*time.Second, func() {
		s.refresh(session)
	})
}

// refresh gets a new subscription token and sends it to the server, for the
// subscribed session it was scheduled in. It stops as soon as that session has
// ended: sent while the subscription resubscribes, the server rejects the
// refresh as not subscribed, and after the resubscribe it would run next to the
// new session's own refresh.
func (s *Subscription) refresh(session uint64) {
	s.mu.RLock()
	invalidations := s.invalidations
	s.mu.RUnlock()
	if !s.isRefreshCurrent(session, invalidations) {
		return
	}
	token, err := s.getSubscriptionToken(s.Channel)
	if !s.isRefreshCurrent(session, invalidations) {
		return
	}
	if err != nil {
		if errors.Is(err, ErrUnauthorized) {
			s.unsubscribeIfRefreshCurrent(session, invalidations, unsubscribedUnauthorized, "unauthorized")
			return
		}
		s.emitError(SubscriptionRefreshError{Err: err})
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.subscribedSession == session {
			s.scheduleSubRefresh(10)
		}
		return
	}
	if token == "" {
		s.unsubscribeIfRefreshCurrent(session, invalidations, unsubscribedUnauthorized, "unauthorized")
		return
	}
	// Cache the refreshed token: a resubscribe (for example after a
	// reconnect) reuses the cached token and sending the previous — by
	// then expired — one would make the server reject the subscribe with
	// error 109. Same as Client.sendRefresh does for the connection token.
	s.mu.Lock()
	if !s.isRefreshCurrentLocked(session, invalidations) {
		s.mu.Unlock()
		return
	}
	s.token = token
	s.mu.Unlock()

	s.centrifuge.sendSubRefresh(s.Channel, token, func(result *protocol.SubRefreshResult, err error) {
		if !s.isRefreshCurrent(session, invalidations) {
			// E.g. failed with ErrClientDisconnected by a reconnect.
			return
		}
		if err != nil {
			s.emitError(SubscriptionRefreshError{Err: err})
			var serverError *Error
			if errors.As(err, &serverError) && !serverError.Temporary {
				s.unsubscribeIfRefreshCurrent(session, invalidations, serverError.Code, serverError.Message)
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.subscribedSession == session {
				s.scheduleSubRefresh(10)
			}
			return
		}
		if result.Expires {
			s.mu.Lock()
			if s.subscribedSession == session {
				s.scheduleSubRefresh(result.Ttl)
			}
			s.mu.Unlock()
		}
	})
}

// unsubscribeIfRefreshCurrent unsubscribes on a refresh failure unless the
// subscribed session the refresh started in has ended: the subscription may have
// resubscribed since the check before GetToken or the OnError handler, and a
// failure of the ended session must not unsubscribe the new one.
func (s *Subscription) unsubscribeIfRefreshCurrent(session, invalidations uint64, code uint32, reason string) {
	s.mu.Lock()
	if !s.isRefreshCurrentLocked(session, invalidations) {
		s.mu.Unlock()
		return
	}
	s.sendUnsubscribeLocked()
	s.moveToUnsubscribedLocked(code, reason, ErrSubscriptionUnsubscribed)
}

// isRefreshCurrent reports whether the subscription is still in the subscribed
// session a refresh was scheduled in.
func (s *Subscription) isRefreshCurrent(session, invalidations uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isRefreshCurrentLocked(session, invalidations)
}

// isRefreshCurrentLocked is isRefreshCurrent that also requires no state
// invalidation since the refresh started: its token was obtained before it.
// Lock must be held outside.
func (s *Subscription) isRefreshCurrentLocked(session, invalidations uint64) bool {
	return s.state == SubStateSubscribed && s.subscribedSession == session && s.invalidations == invalidations
}
