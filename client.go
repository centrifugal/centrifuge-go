package centrifuge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/centrifugal/protocol"
	"google.golang.org/protobuf/encoding/protojson"
)

// State of client connection.
type State string

// Describe client connection states.
const (
	StateDisconnected State = "disconnected"
	StateConnecting   State = "connecting"
	StateConnected    State = "connected"
	StateClosed       State = "closed"
)

// Client represents client connection to Centrifugo or Centrifuge
// library based server. It provides methods to set various event
// handlers, subscribe channels, call RPC commands etc. Call client
// Connect method to trigger actual connection with a server. Call client
// Close method to clean up state when you don't need client instance
// anymore.
type Client struct {
	futureID  uint64
	cmdID     uint32
	mu        sync.RWMutex
	endpoints []string
	round     int
	// transportIndex is the transport to connect with: 0 is the main endpoint, i
	// is config.Fallbacks[i-1]. It stays once transportReached, i.e. when the
	// server was reached over it. nextTransportNow says that the next attempt is
	// with a transport not tried yet, so it needs no delay. Guarded by mu.
	transportIndex   int
	transportReached bool
	triedAll         bool
	nextTransportNow bool
	// connectAttempt identifies the connect attempt in progress. It changes
	// when a new attempt starts, when the transport of the attempt closes and
	// when the client disconnects, so a superseded attempt stops at its next
	// check instead of connecting. Guarded by mu.
	connectAttempt uint64
	protocolType   protocol.Type
	config         Config
	token          string
	data           protocol.Raw
	// transport is written with both mu and transportMu held (see
	// setTransportLocked). send reads it under transportMu only: it's called
	// both with and without mu held.
	transportMu    sync.RWMutex
	transport      transport
	disconnectedCh chan struct{}
	state          State
	// connected mirrors state == StateConnected (see setStateLocked) for
	// subscriptions, which check it under their own lock, sometimes with mu
	// held as well.
	connected  atomic.Bool
	subs       map[string]*Subscription
	serverSubs map[string]*serverSub
	// Channel compaction: numeric channel ID → subscription, used to route pushes
	// that carry an ID instead of the string channel name. Guarded by its own leaf
	// mutex (never held while calling into Client or Subscription methods) because
	// subscriptions register under their own mu while the client may hold c.mu
	// when calling into subscriptions.
	subsByIDMu sync.RWMutex
	subsByID   map[int64]*Subscription
	// connGeneration identifies the current connected session. Bumped whenever
	// the connected state is cleared. Captured by the subscribe pipeline before
	// sending and compared when processing the reply, so a reply from a
	// torn-down connection can't flip a subscription to Subscribed after the
	// teardown already moved it to Subscribing.
	connGeneration    atomic.Int64
	requestsMu        sync.RWMutex
	requests          map[uint32]request
	receive           chan []byte
	reconnectAttempts int
	// badDataAttempts counts connections in a row that ended with data that
	// can't be decoded, see countBadDataLocked.
	badDataAttempts   int
	connectedAt       time.Time
	reconnectStrategy reconnectStrategy
	events            *eventHub
	sendPong          bool
	delayPing         chan struct{}
	closeCh           chan struct{}
	connectFutures    map[uint64]connectFuture
	cbQueue           *cbQueue
	// eventQueue is cbQueue, kept after Close clears cbQueue: a closed queue
	// ignores what is pushed. See queueEvent.
	eventQueue      *cbQueue
	reconnectTimer  *time.Timer
	refreshTimer    *time.Timer
	refreshRequired bool
	// The token of the last connect command.
	sentToken    string
	logCh        chan LogEntry
	logCloseCh   chan struct{}
	logCloseOnce sync.Once
}

// NewJsonClient initializes Client which uses JSON-based protocol internally.
// After client initialized call Client.Connect method. Use Client.NewSubscription to
// create Subscription objects.
// The provided endpoint must be a valid URL with ws:// or wss:// scheme, which means
// WebSocket, or with http:// or https:// scheme, which means HTTP streaming –
// otherwise NewJsonClient will panic. See Config.Fallbacks for other transports to try.
func NewJsonClient(endpoint string, config Config) *Client {
	return newClient(endpoint, false, config)
}

// NewProtobufClient initializes Client which uses Protobuf-based protocol internally.
// After client initialized call Client.Connect method. Use Client.NewSubscription to
// create Subscription objects.
// The provided endpoint must be a valid URL with ws:// or wss:// scheme, which means
// WebSocket, or with http:// or https:// scheme, which means HTTP streaming –
// otherwise NewProtobufClient will panic. See Config.Fallbacks for other transports to try.
func NewProtobufClient(endpoint string, config Config) *Client {
	return newClient(endpoint, true, config)
}

func (c *Client) logLevelEnabled(level LogLevel) bool {
	return c.config.LogLevel > LogLevelNone && level >= c.config.LogLevel
}

func (c *Client) log(level LogLevel, message string, fields map[string]string) {
	logEntry := LogEntry{
		Level:   level,
		Message: message,
		Fields:  fields,
	}
	select {
	case c.logCh <- logEntry:
	default:
		// If log channel is full, drop the log entry.
	}
}

func (c *Client) handleLogs() {
	for {
		select {
		case entry := <-c.logCh:
			c.config.LogHandler(entry)
		case <-c.logCloseCh:
			return
		}
	}
}

func (c *Client) traceOutCmd(cmd *protocol.Command) {
	jsonBytes, err := json.Marshal(cmd)
	if err != nil {
		jsonBytes, _ = protojson.Marshal(cmd)
	}
	c.log(LogLevelTrace, "-out->", map[string]string{"command": string(jsonBytes)})
}

func (c *Client) traceInReply(rep *protocol.Reply) {
	jsonBytes, err := json.Marshal(rep)
	if err != nil {
		jsonBytes, _ = protojson.Marshal(rep)
	}
	c.log(LogLevelTrace, "<-in--", map[string]string{"reply": string(jsonBytes)})
}

func (c *Client) traceInPush(push *protocol.Push) {
	jsonBytes, err := json.Marshal(push)
	if err != nil {
		jsonBytes, _ = protojson.Marshal(push)
	}
	c.log(LogLevelTrace, "<-in--", map[string]string{"push": string(jsonBytes)})
}

func newClient(endpoint string, isProtobuf bool, config Config) *Client {
	if config.ReadTimeout == 0 {
		config.ReadTimeout = 5 * time.Second
	}
	if config.WriteTimeout == 0 {
		config.WriteTimeout = time.Second
	}
	if config.HandshakeTimeout == 0 {
		config.HandshakeTimeout = time.Second
	}
	if config.MaxServerPingDelay == 0 {
		config.MaxServerPingDelay = 10 * time.Second
	}
	if config.Header == nil {
		config.Header = http.Header{}
	}
	if config.Name == "" {
		config.Name = "go"
	}

	// We support setting multiple endpoints to try in round-robin fashion. But
	// for now this feature is not documented and used for internal tests. In most
	// cases there should be a single public server WS endpoint.
	endpoints := strings.Split(endpoint, ",")
	if len(endpoints) == 0 {
		panic("connection endpoint required")
	}
	rand.Shuffle(len(endpoints), func(i, j int) {
		endpoints[i], endpoints[j] = endpoints[j], endpoints[i]
	})
	for _, e := range endpoints {
		if !strings.HasPrefix(e, "ws") && !isHTTPEndpoint(e) {
			panic(fmt.Sprintf("unsupported connection endpoint: %s", e))
		}
	}
	for _, f := range config.Fallbacks {
		switch {
		case f.Transport == TransportWebsocket && (strings.HasPrefix(f.Endpoint, "ws://") || strings.HasPrefix(f.Endpoint, "wss://")):
		case f.Transport == TransportHTTPStream && isHTTPEndpoint(f.Endpoint):
		default:
			panic(fmt.Sprintf("unsupported fallback: transport %q with endpoint %s", f.Transport, f.Endpoint))
		}
	}
	config.Fallbacks = append([]TransportEndpoint(nil), config.Fallbacks...)
	if config.EmulationEndpoint != "" && !isHTTPEndpoint(config.EmulationEndpoint) {
		panic(fmt.Sprintf("unsupported emulation endpoint: %s", config.EmulationEndpoint))
	}

	protocolType := protocol.TypeJSON
	if isProtobuf {
		protocolType = protocol.TypeProtobuf
	}

	client := &Client{
		endpoints:         endpoints,
		config:            config,
		state:             StateDisconnected,
		protocolType:      protocolType,
		subs:              make(map[string]*Subscription),
		subsByID:          make(map[int64]*Subscription),
		serverSubs:        make(map[string]*serverSub),
		requests:          make(map[uint32]request),
		reconnectStrategy: newBackoffReconnect(config.MinReconnectDelay, config.MaxReconnectDelay),
		delayPing:         make(chan struct{}, 32),
		events:            newEventHub(),
		connectFutures:    make(map[uint64]connectFuture),
		token:             config.Token,
		data:              config.Data,
		logCh:             make(chan LogEntry, 256),
		logCloseCh:        make(chan struct{}),
	}

	// Queue to run callbacks on.
	client.cbQueue = &cbQueue{
		closeCh: make(chan struct{}),
		notify:  make(chan struct{}, 1),
	}
	client.eventQueue = client.cbQueue
	go client.cbQueue.dispatch()
	if client.config.LogLevel > 0 {
		go client.handleLogs()
	}
	return client
}

func isHTTPEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// Connect dials to server and sends connect message. Will return an error if first
// dial with a server failed. In case of failure client will automatically reconnect.
// To temporary disconnect from a server call Client.Disconnect.
//
// Over HTTP streaming it waits until the server accepts the request, up to
// Config.ReadTimeout.
//
// With Config.Fallbacks Connect doesn't wait: the client connects in the
// background, and failures are only reported to the handler set with
// Client.OnError. The only error then is ErrClientClosed.
func (c *Client) Connect() error {
	return c.startConnecting()
}

// Disconnect client from server. It's still possible to connect again later. If
// you don't need Client anymore – use Client.Close.
func (c *Client) Disconnect() error {
	if c.isClosed() {
		return ErrClientClosed
	}
	c.moveToDisconnected(disconnectedDisconnectCalled, "disconnect called")
	return nil
}

// Close closes Client and cleanups resources. Client is unusable after this. Use this
// method if you don't need client anymore, otherwise look at Client.Disconnect.
//
// Close doesn't wait for event handlers. One may still run when it returns, and the
// events of the close itself come after it. Messages and errors not delivered yet are
// dropped. DisconnectedEvent is the last event: wait for it if you need all handlers to
// be done. It doesn't come if the client was disconnected already.
func (c *Client) Close() {
	if c.isClosed() {
		return
	}
	c.moveToClosed()
	c.logCloseOnce.Do(func() {
		close(c.logCloseCh)
	})
}

// State returns current Client state. Note that while you are processing
// this state - Client can move to a new one.
func (c *Client) State() State {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// SetToken allows updating Client's connection token.
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	c.token = token
	if c.config.GetToken == nil {
		// Without GetToken only the application can replace an expired token
		// (e.g. after a connect error 109): connect with this one instead of
		// asking for GetToken again. With GetToken the flag stays, since the
		// token set here may be the stale one.
		c.refreshRequired = false
	}
	c.mu.Unlock()
}

// NewSubscription allocates new Subscription on a channel. As soon as Subscription
// successfully created Client keeps reference to it inside internal map registry to
// manage automatic resubscribe on reconnect. After creating Subscription call its
// Subscription.Subscribe method to actually start subscribing process. To temporarily
// unsubscribe call Subscription.Unsubscribe. If you finished with Subscription then
// you can remove it from the internal registry by calling Client.RemoveSubscription
// method.
func (c *Client) NewSubscription(channel string, config ...SubscriptionConfig) (*Subscription, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var sub *Subscription
	if _, ok := c.subs[channel]; ok {
		return nil, ErrDuplicateSubscription
	}
	if len(config) == 1 && config[0].TagsFilter != nil && config[0].Delta != DeltaTypeNone {
		return nil, errors.New("cannot use delta and tags filter together")
	}
	sub = newSubscription(c, channel, config...)
	c.subs[channel] = sub
	return sub, nil
}

// RemoveSubscription removes Subscription from the internal client registry.
// Make sure Subscription is in unsubscribed state before removing it.
func (c *Client) RemoveSubscription(sub *Subscription) error {
	// Subscribe changes the state with this lock held: it can't come between the
	// check and the removal.
	c.mu.Lock()
	defer c.mu.Unlock()
	if sub.State() != SubStateUnsubscribed {
		return errors.New("subscription must be unsubscribed to be removed")
	}
	// Removing an already removed Subscription must not remove a newer one to
	// the same channel.
	if c.subs[sub.Channel] == sub {
		delete(c.subs, sub.Channel)
	}
	return nil
}

// GetSubscription allows getting Subscription from the internal client registry.
func (c *Client) GetSubscription(channel string) (*Subscription, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, ok := c.subs[channel]
	return s, ok
}

// Subscriptions returns a map with all currently registered client-side subscriptions.
func (c *Client) Subscriptions() map[string]*Subscription {
	subs := make(map[string]*Subscription)
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.subs {
		subs[k] = v
	}
	return subs
}

// Send message to server without waiting for response. Over HTTP streaming a
// message is sent after Send returned: a Disconnect or Close right after it can
// drop the message.
// Message handler must be registered on server.
func (c *Client) Send(ctx context.Context, data []byte) error {
	if c.isClosed() {
		return ErrClientClosed
	}
	errCh := make(chan error, 1)
	c.onConnect(func(err error) {
		if err != nil {
			errCh <- err
			return
		}
		select {
		case <-ctx.Done():
			errCh <- ctx.Err()
			return
		default:
		}
		cmd := &protocol.Command{}
		params := &protocol.SendRequest{
			Data: data,
		}
		cmd.Send = params
		errCh <- c.send(cmd)
	})

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// RPCResult contains data returned from server as RPC result.
type RPCResult struct {
	Data []byte
}

// RPC allows sending data to a server and waiting for a response.
// RPC handler must be registered on server.
func (c *Client) RPC(ctx context.Context, method string, data []byte) (RPCResult, error) {
	if c.isClosed() {
		return RPCResult{}, ErrClientClosed
	}
	resCh := make(chan RPCResult, 1)
	errCh := make(chan error, 1)
	c.sendRPC(ctx, method, data, func(result RPCResult, err error) {
		resCh <- result
		errCh <- err
	})

	select {
	case <-ctx.Done():
		return RPCResult{}, ctx.Err()
	case res := <-resCh:
		return res, <-errCh
	}
}

func (c *Client) nextCmdID() uint32 {
	for {
		// 0 isn't a valid command id: a server closes the connection on it, and
		// a reply with id 0 is a ping.
		if id := atomic.AddUint32(&c.cmdID, 1); id != 0 {
			return id
		}
	}
}

func (c *Client) isConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state == StateConnected
}

// setStateLocked changes the client state. Lock must be held outside.
func (c *Client) setStateLocked(state State) {
	c.state = state
	c.connected.Store(state == StateConnected)
}

func (c *Client) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state == StateClosed
}

func (c *Client) sendRPC(ctx context.Context, method string, data []byte, fn func(RPCResult, error)) {
	c.onConnect(func(err error) {
		select {
		case <-ctx.Done():
			fn(RPCResult{}, ctx.Err())
			return
		default:
		}
		if err != nil {
			fn(RPCResult{}, err)
			return
		}
		cmd := &protocol.Command{
			Id: c.nextCmdID(),
		}

		params := &protocol.RPCRequest{
			Data:   data,
			Method: method,
		}

		cmd.Rpc = params

		err = c.sendAsync(cmd, func(r *protocol.Reply, err error) {
			if err != nil {
				fn(RPCResult{}, err)
				return
			}
			if r.Error != nil {
				fn(RPCResult{}, errorFromProto(r.Error))
				return
			}
			fn(RPCResult{Data: r.Rpc.Data}, nil)
		})
		if err != nil {
			fn(RPCResult{}, err)
			return
		}
	})
}

func (c *Client) moveToDisconnected(code uint32, reason string) {
	c.moveToDisconnectedIf(nil, &disconnect{Code: code, Reason: reason})
}

// moveToDisconnectedFrom is moveToDisconnected for a disconnect reported for
// transport t (nil when not tied to a transport). It does nothing when t is no
// longer the client's current transport.
func (c *Client) moveToDisconnectedFrom(t transport, d *disconnect) {
	c.moveToDisconnectedIf(func() bool { return t == nil || c.transport == t }, d)
}

// moveToDisconnectedIf is moveToDisconnected when current (nil means always),
// checked in the same lock hold, reports true: a disconnect decided by a
// connect attempt or a refresh superseded meanwhile must not end a newer
// connection. The error in d, if any, is reported before the disconnect.
func (c *Client) moveToDisconnectedIf(current func() bool, d *disconnect) bool {
	c.mu.Lock()
	if c.state == StateDisconnected || c.state == StateClosed || (current != nil && !current()) {
		c.mu.Unlock()
		return false
	}
	c.connectAttempt++
	if c.transport != nil {
		_ = c.transport.Close()
		c.setTransportLocked(nil)
	}

	prevState := c.state
	if d.Code == disconnectInvalidToken && prevState == StateConnecting &&
		c.config.GetToken != nil && c.token == c.sentToken {
		// The server refused the token of the connect: a later Connect gets a new one
		// instead of trying the same again, unless the application set one meanwhile.
		c.token = ""
	}
	c.setStateLocked(StateDisconnected)
	c.clearConnectedState()
	c.resolveConnectFutures(ErrClientDisconnected)

	// Subscriptions move to subscribing in the same lock hold as the client: a
	// connect right after the lock is released must find them subscribing, or
	// it won't resubscribe them. All the events are queued in this lock hold too
	// (see queueEvent).
	for _, s := range c.subs {
		s.mu.Lock()
		s.moveToSubscribingLocked(subscribingTransportClosed, "transport closed")
		s.mu.Unlock()
	}
	serverSubsToUnsubscribe := make([]string, 0, len(c.serverSubs))
	for ch := range c.serverSubs {
		serverSubsToUnsubscribe = append(serverSubsToUnsubscribe, ch)
	}

	if prevState == StateConnected {
		var serverSubscribingHandler ServerSubscribingHandler
		if c.events != nil && c.events.onServerSubscribing != nil {
			serverSubscribingHandler = c.events.onServerSubscribing
		}
		if serverSubscribingHandler != nil {
			c.queueEvent(func() {
				for _, ch := range serverSubsToUnsubscribe {
					serverSubscribingHandler(ServerSubscribingEvent{Channel: ch})
				}
			})
		}
	}

	c.queueTransportErrorLocked(d.Err)
	var handler DisconnectHandler
	if c.events != nil && c.events.onDisconnected != nil {
		handler = c.events.onDisconnected
	}
	if handler != nil {
		c.queueEvent(func() {
			event := DisconnectedEvent{Code: d.Code, Reason: d.Reason}
			handler(event)
		})
	}
	c.mu.Unlock()
	return true
}

// moveToConnectingFrom moves the client to connecting for a disconnect reported
// for transport t (nil when not tied to a transport). It does nothing when t is
// no longer the client's current transport. When t belongs to the connect attempt
// in progress, the attempt is retried right away: its connect reply won't come.
func (c *Client) moveToConnectingFrom(t transport, d *disconnect) {
	code, reason := d.Code, d.Reason
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "moving client to connecting state", map[string]string{
			"code":   strconv.Itoa(int(code)),
			"reason": reason,
		})
	}
	c.mu.Lock()
	if t != nil && c.transport != t {
		c.mu.Unlock()
		return
	}
	if t != nil && c.state == StateConnecting {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "transport closed while connecting, retry", nil)
		}
		c.connectAttempt++
		c.attemptFailedLocked(t)
		c.setTransportLocked(nil)
		_ = t.Close()
		c.clearConnectedState()
		if d.Err != nil {
			// Reported once the attempt is over: its timeout can't fire while
			// the handler runs, and report the same failure again.
			attempt := c.connectAttempt
			c.mu.Unlock()
			c.handleError(TransportError{d.Err})
			c.mu.Lock()
			if !c.isCurrentAttemptLocked(attempt) {
				c.mu.Unlock()
				return
			}
		}
		c.scheduleReconnectLocked()
		c.mu.Unlock()
		return
	}
	if c.state == StateDisconnected || c.state == StateClosed || c.state == StateConnecting {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "client already in state that does not require extra work", map[string]string{
				"state": string(c.state),
			})
		}
		c.mu.Unlock()
		return
	}
	if c.transport != nil {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "closing non-nil transport", nil)
		}
		if c.transport.worksBothWays() {
			c.reconnectAttempts = 0
		}
		c.countBadDataLocked(d)
		_ = c.transport.Close()
		c.setTransportLocked(nil)
	}

	c.setStateLocked(StateConnecting)
	teardownAttempt := c.connectAttempt
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "client moved to connecting state", nil)
	}
	c.clearConnectedState()
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "cleared connected state", nil)
	}
	c.resolveConnectFutures(ErrClientDisconnected)
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "resolved connect futures", nil)
	}

	// Subscriptions move to subscribing in the same lock hold as the client: a
	// connect right after the lock is released must find them subscribing, or
	// it won't resubscribe them. All the events are queued in this lock hold too
	// (see queueEvent), and waited for after it.
	for _, s := range c.subs {
		s.mu.Lock()
		s.moveToSubscribingLocked(subscribingTransportClosed, "transport closed")
		s.mu.Unlock()
	}
	serverSubsToUnsubscribe := make([]string, 0, len(c.serverSubs))
	for ch := range c.serverSubs {
		serverSubsToUnsubscribe = append(serverSubsToUnsubscribe, ch)
	}

	last := c.queueTransportErrorLocked(d.Err)
	var serverSubscribingHandler ServerSubscribingHandler
	if c.events != nil && c.events.onServerSubscribing != nil {
		serverSubscribingHandler = c.events.onServerSubscribing
	}
	if serverSubscribingHandler != nil {
		last = c.queueEvent(func() {
			for _, ch := range serverSubsToUnsubscribe {
				serverSubscribingHandler(ServerSubscribingEvent{Channel: ch})
			}
		})
	}

	var handler ConnectingHandler
	if c.events != nil && c.events.onConnecting != nil {
		handler = c.events.onConnecting
	}
	if handler != nil {
		last = c.queueEvent(func() {
			event := ConnectingEvent{Code: code, Reason: reason}
			handler(event)
		})
	}
	c.mu.Unlock()

	// The reconnect is scheduled after the handlers ran: they may disconnect.
	c.waitEvent(last)
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "connecting events called", nil)
	}

	c.mu.Lock()
	// A Disconnect() and a Connect() while the handlers ran started a newer
	// attempt, which must not be replaced by a reconnect scheduled here.
	if c.state != StateConnecting || c.connectAttempt != teardownAttempt {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "not in connecting state, no need to reconnect", map[string]string{
				"state": string(c.state),
			})
		}
		c.mu.Unlock()
		return
	}
	c.scheduleReconnectLocked()
	c.mu.Unlock()
}

// queueTransportErrorLocked queues the report of err, if there is one, in the
// lock hold of the state change it caused, see queueEvent.
func (c *Client) queueTransportErrorLocked(err error) chan struct{} {
	if err == nil || c.events == nil || c.events.onError == nil {
		return nil
	}
	handler := c.events.onError
	return c.queueData(func() {
		handler(ErrorEvent{Error: TransportError{err}})
	})
}

// countBadDataLocked makes the reconnect delay grow while connections keep ending
// with data that can't be decoded: a faulty server can send it after every
// connect, which alone starts the delay from the minimum. Called when an
// established connection ends.
func (c *Client) countBadDataLocked(d *disconnect) {
	maxDelay := c.config.MaxReconnectDelay
	if maxDelay == 0 {
		maxDelay = defaultMaxReconnectDelay
	}
	if !d.BadData || time.Since(c.connectedAt) > maxDelay {
		c.badDataAttempts = 0
	}
	if d.BadData {
		c.reconnectAttempts = max(c.reconnectAttempts, c.badDataAttempts)
		c.badDataAttempts++
	}
}

// attemptFailedLocked is called once for each attempt to connect that failed,
// before the next one is scheduled, with its transport (nil when it could not be
// created). It moves the client to the next transport if this one has not reached
// the server.
func (c *Client) attemptFailedLocked(t transport) {
	if len(c.config.Fallbacks) == 0 {
		return
	}
	if t != nil && t.reachedServer() {
		c.transportReached = true
	}
	if c.transportReached {
		return
	}
	c.transportIndex = (c.transportIndex + 1) % (len(c.config.Fallbacks) + 1)
	if c.transportIndex == 0 {
		c.triedAll = true
	}
	c.nextTransportNow = !c.triedAll
}

// transportEndpointLocked returns what to connect with in the given round.
func (c *Client) transportEndpointLocked(round int) TransportEndpoint {
	if c.transportIndex > 0 {
		return c.config.Fallbacks[c.transportIndex-1]
	}
	endpoint := c.endpoints[round%len(c.endpoints)]
	if isHTTPEndpoint(endpoint) {
		return TransportEndpoint{Transport: TransportHTTPStream, Endpoint: endpoint}
	}
	return TransportEndpoint{Transport: TransportWebsocket, Endpoint: endpoint}
}

func (c *Client) newTransport(e TransportEndpoint) (transport, error) {
	if e.Transport == TransportHTTPStream {
		emulationEndpoint := c.config.EmulationEndpoint
		if emulationEndpoint == "" {
			u, err := url.Parse(e.Endpoint)
			if err != nil {
				return nil, err
			}
			emulationEndpoint = (&url.URL{Scheme: u.Scheme, User: u.User, Host: u.Host, Path: "/emulation"}).String()
		}
		return newHTTPStreamTransport(e.Endpoint, emulationEndpoint, c.protocolType, httpStreamConfig{
			Proxy:            c.config.Proxy,
			NetDialContext:   c.config.NetDialContext,
			TLSConfig:        c.config.TLSConfig,
			HandshakeTimeout: c.config.HandshakeTimeout,
			RequestTimeout:   c.config.ReadTimeout,
			CookieJar:        c.config.CookieJar,
			Header:           c.config.Header,
		}), nil
	}
	return newWebsocketTransport(e.Endpoint, c.protocolType, websocketConfig{
		Proxy:             c.config.Proxy,
		NetDialContext:    c.config.NetDialContext,
		TLSConfig:         c.config.TLSConfig,
		HandshakeTimeout:  c.config.HandshakeTimeout,
		EnableCompression: c.config.EnableCompression,
		CookieJar:         c.config.CookieJar,
		Header:            c.config.Header,
	})
}

func (c *Client) scheduleReconnectLocked() {
	nextTransportNow := c.nextTransportNow
	c.nextTransportNow = false
	if !nextTransportNow {
		c.reconnectAttempts++
	}
	if c.reconnectTimer != nil {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "stopping previous reconnect timer", nil)
		}
		c.reconnectTimer.Stop()
		c.reconnectTimer = nil
	}
	var reconnectDelay time.Duration
	if !nextTransportNow {
		reconnectDelay = c.getReconnectDelay()
	}
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "reconnect with delay", map[string]string{
			"delay": reconnectDelay.String(),
		})
	}
	c.reconnectTimer = time.AfterFunc(reconnectDelay, func() {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "reconnect timer fired, start reconnecting", nil)
		}
		_ = c.startReconnecting()
	})
}

func (c *Client) moveToClosed() {
	c.mu.Lock()
	if c.state == StateClosed {
		c.mu.Unlock()
		return
	}
	// Close is one transition: the closed state is set in the same lock hold as
	// the connection is ended, so no Connect can start a new connection in
	// between. Subscriptions are then unsubscribed and the disconnect reported,
	// in that order, without moving through subscribing.
	prevState := c.state
	c.setStateLocked(StateClosed)
	c.connectAttempt++
	if c.transport != nil {
		_ = c.transport.Close()
		c.setTransportLocked(nil)
	}
	c.clearConnectedState()
	c.resolveConnectFutures(ErrClientDisconnected)

	subsToUnsubscribe := make([]*Subscription, 0, len(c.subs))
	for _, s := range c.subs {
		s.mu.Lock()
		if s.state == SubStateUnsubscribed {
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()
		subsToUnsubscribe = append(subsToUnsubscribe, s)
	}
	serverSubsToUnsubscribe := make([]string, 0, len(c.serverSubs))
	for ch := range c.serverSubs {
		serverSubsToUnsubscribe = append(serverSubsToUnsubscribe, ch)
	}
	c.mu.Unlock()

	for _, s := range subsToUnsubscribe {
		s.moveToUnsubscribed(unsubscribedClientClosed, "client closed")
	}

	var serverUnsubscribedHandler ServerUnsubscribedHandler
	if c.events != nil && c.events.onServerUnsubscribed != nil {
		serverUnsubscribedHandler = c.events.onServerUnsubscribed
	}
	if serverUnsubscribedHandler != nil {
		c.runHandlerAsync(func() {
			for _, ch := range serverSubsToUnsubscribe {
				serverUnsubscribedHandler(ServerUnsubscribedEvent{Channel: ch})
			}
		})
	}

	if prevState != StateDisconnected {
		var handler DisconnectHandler
		if c.events != nil && c.events.onDisconnected != nil {
			handler = c.events.onDisconnected
		}
		if handler != nil {
			c.runHandlerAsync(func() {
				handler(DisconnectedEvent{Code: disconnectedDisconnectCalled, Reason: "disconnect called"})
			})
		}
	}

	c.mu.Lock()
	queue := c.cbQueue
	c.disconnectedCh = nil
	c.cbQueue = nil
	c.mu.Unlock()
	// Handlers still in the queue run after this, the queue ends with the last of
	// them. Close doesn't wait for them: a handler may wait for the goroutine that
	// calls Close.
	if queue != nil {
		queue.close()
	}
}

func (c *Client) handleError(err error) {
	var handler ErrorHandler
	if c.events != nil && c.events.onError != nil {
		handler = c.events.onError
	}
	if handler != nil {
		c.runHandlerSyncReentrant(func() {
			handler(ErrorEvent{Error: err})
		})
	}
}

// Lock must be held outside.
func (c *Client) clearConnectedState() {
	// The connected session ends here: stale subscribe replies still in flight
	// through the processing pipeline must not be applied anymore (see the
	// generation check in moveToSubscribed). Bumped before subscriptions are
	// moved to subscribing (callers run the moveToSubscribing loops after this
	// method returns), so a reply observing the old generation is guaranteed
	// to have fully applied before the teardown touches subscription state.
	c.connGeneration.Add(1)
	// Channel compaction IDs are scoped to a server session — drop the routing
	// registry; each resubscribe re-registers a fresh ID.
	c.subsByIDMu.Lock()
	c.subsByID = make(map[int64]*Subscription)
	c.subsByIDMu.Unlock()
	if c.reconnectTimer != nil {
		c.reconnectTimer.Stop()
		c.reconnectTimer = nil
	}
	if c.refreshTimer != nil {
		c.refreshTimer.Stop()
		c.refreshTimer = nil
	}
	if c.closeCh != nil {
		close(c.closeCh)
		c.closeCh = nil
	}

	c.requestsMu.Lock()
	reqs := make(map[uint32]request, len(c.requests))
	for uid, req := range c.requests {
		reqs[uid] = req
	}
	c.requests = make(map[uint32]request)
	c.requestsMu.Unlock()

	for _, req := range reqs {
		if req.cb != nil {
			go req.cb(nil, ErrClientDisconnected)
		}
	}
}

// invalidateConnectionState handles a "state invalidated" disconnect (code
// 3014): a client with GetToken drops the connection token (so a fresh one is
// fetched on reconnect, via refreshRequired), and every subscription's cached
// state is invalidated. A client without GetToken reconnects with the token it
// has; the server rejects it if it's no longer valid. The actual reconnect is
// performed by the caller.
func (c *Client) invalidateConnectionState() {
	c.mu.Lock()
	if c.config.GetToken != nil {
		c.token = ""
		c.refreshRequired = true
	}
	subs := make([]*Subscription, 0, len(c.subs))
	for _, s := range c.subs {
		subs = append(subs, s)
	}
	for _, s := range c.serverSubs {
		// Reset cached recovery position to a deliberately unrecoverable one,
		// same as for client-side subscriptions above: Recoverable stays as-is,
		// but the next connect request must not ask the server to recover from
		// a position that predates the state invalidation.
		s.Offset = 0
		s.Epoch = stateInvalidatedEpoch
	}
	c.mu.Unlock()
	for _, s := range subs {
		s.invalidateState()
	}
}

func (c *Client) handleDisconnect(d *disconnect) {
	c.handleTransportDisconnect(nil, d)
}

// handleTransportDisconnect handles a disconnect reported for transport t (nil
// when not tied to a transport). A report for a transport that was already
// replaced or closed by a teardown is outdated: it must not tear down a newer
// connection.
func (c *Client) handleTransportDisconnect(t transport, d *disconnect) {
	if d == nil {
		d = &disconnect{
			Code:      connectingTransportClosed,
			Reason:    "transport closed",
			Reconnect: true,
		}
	}
	if t != nil {
		c.mu.RLock()
		current := c.transport == t
		c.mu.RUnlock()
		if !current {
			return
		}
	}
	if d.Code == disconnectedStateInvalidated {
		// State invalidated delivered as a WebSocket close frame (the usual
		// path; the Disconnect-push path is handled in handlePush).
		c.invalidateConnectionState()
	}
	if d.Reconnect {
		c.moveToConnectingFrom(t, d)
	} else {
		c.moveToDisconnectedFrom(t, d)
	}
}

func (c *Client) waitServerPing(t transport, disconnectCh chan struct{}, pingInterval uint32) {
	timeout := c.config.MaxServerPingDelay + time.Duration(pingInterval)*time.Second
	for {
		select {
		case <-c.delayPing:
		case <-time.After(timeout):
			go c.handleTransportDisconnect(t, &disconnect{Code: connectingNoPing, Reason: "no ping", Reconnect: true})
		case <-disconnectCh:
			return
		}
	}
}

func (c *Client) readOnce(t transport) error {
	reply, disconnect, err := t.Read()
	if err != nil {
		go c.handleTransportDisconnect(t, disconnect)
		return err
	}
	c.handle(t, reply)
	return nil
}

func (c *Client) reader(t transport, disconnectCh chan struct{}) {
	defer close(disconnectCh)
	for {
		err := c.readOnce(t)
		if err != nil {
			return
		}
	}
}

func (c *Client) runHandlerSync(fn func()) {
	c.mu.RLock()
	queue := c.cbQueue
	c.mu.RUnlock()
	if queue == nil {
		return
	}
	waitCh := make(chan struct{})
	if !queue.push(func(delay time.Duration) {
		defer close(waitCh)
		c.runUnlessClosed(fn)
	}) {
		// The queue is closed and won't run fn.
		return
	}
	<-waitCh
}

// runHandlerSyncReentrant is runHandlerSync for paths an application call can
// reach from inside an event handler, e.g. Connect() in OnDisconnected. There
// waiting would wait for that handler itself, so fn is queued to run after it.
// Checking for that parses the goroutine's stack, so the paths that run for
// every received message use runHandlerSync.
func (c *Client) runHandlerSyncReentrant(fn func()) {
	c.mu.RLock()
	queue := c.cbQueue
	c.mu.RUnlock()
	if queue != nil && queue.inDispatch() {
		c.runHandlerAsync(func() { c.runUnlessClosed(fn) })
		return
	}
	c.runHandlerSync(fn)
}

func (c *Client) runHandlerAsync(fn func()) {
	c.mu.RLock()
	queue := c.cbQueue
	c.mu.RUnlock()
	if queue == nil {
		return
	}
	queue.push(func(delay time.Duration) {
		fn()
	})
}

// runUnlessClosed drops what waited in the queue when the client was closed: after
// Close only the state changes that led to it are reported.
func (c *Client) runUnlessClosed(fn func()) {
	if !c.isClosed() {
		fn()
	}
}

// queueData is queueEvent for an event that isn't a state change, such as a
// publication or an error: it's dropped when the client is closed before it ran.
func (c *Client) queueData(fn func()) chan struct{} {
	return c.queueEvent(func() { c.runUnlessClosed(fn) })
}

// queueEvent queues fn, which reports a state change to the application, and
// returns a channel closed once fn ran (at once when the queue is closed). It is
// called in the same lock hold as the state change: the queue runs callbacks in
// order, so the application gets the events in the order of the state changes,
// also when a handler changes the state again before an earlier event ran. It
// only takes the queue's own lock, so it is safe under c.mu and s.mu.
func (c *Client) queueEvent(fn func()) chan struct{} {
	done := make(chan struct{})
	if !c.eventQueue.push(func(time.Duration) {
		defer close(done)
		fn()
	}) {
		close(done)
	}
	return done
}

// waitEvent waits until a queued event ran, with no lock held. Not from an
// event handler: the handler would wait for itself.
func (c *Client) waitEvent(done chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
		return
	default:
	}
	if c.eventQueue.inDispatch() {
		return
	}
	<-done
}

func (c *Client) handle(t transport, reply *protocol.Reply) {
	if reply.Id > 0 {
		if c.logLevelEnabled(LogLevelTrace) {
			c.traceInReply(reply)
		}
		req, ok := c.popRequest(reply.Id)
		if ok && req.cb != nil {
			if reply.Error == nil && malformedReply(req.result, reply) {
				// The callback would dereference what's missing: end the
				// connection as for a frame that can't be decoded. The request is
				// put back, so that the call fails with all others, before the
				// event handlers run: a handler may need a lock that the caller
				// holds.
				c.addRequest(reply.Id, req.result, req.cb)
				c.handleTransportDisconnect(t, badData("malformed reply", errors.New("malformed reply")))
				if req, ok := c.popRequest(reply.Id); ok {
					// The transport isn't the current one anymore.
					req.cb(nil, ErrClientDisconnected)
				}
				return
			}
			req.cb(reply, nil)
		}
	} else {
		if reply.Push == nil {
			if c.logLevelEnabled(LogLevelTrace) {
				c.traceInReply(reply)
			}
			// Ping from server, send pong if needed.
			select {
			case c.delayPing <- struct{}{}:
			default:
			}
			// Answer on the transport the ping came from, and only while it is
			// the client's current one: the server disconnects a connection
			// that gets a pong it didn't ask for.
			c.mu.RLock()
			sendPong := c.sendPong && c.transport == t
			c.mu.RUnlock()
			if sendPong {
				cmd := &protocol.Command{}
				_ = c.sendOn(t, cmd)
			}
			return
		}
		if c.logLevelEnabled(LogLevelTrace) {
			c.traceInPush(reply.Push)
		}
		c.mu.Lock()
		if c.state != StateConnected || c.transport != t {
			c.mu.Unlock()
			return
		}
		// The connection may end before the push is handled: each handler checks
		// the generation again in the lock hold of its change.
		generation := c.connGeneration.Load()
		c.mu.Unlock()
		c.handlePush(t, generation, reply.Push)
	}
}

func (c *Client) handleMessage(generation int64, msg *protocol.Message) error {
	c.mu.Lock()
	var done chan struct{}
	// The connection may have ended since the push was read. Queued in this lock
	// hold (see queueEvent).
	if c.state == StateConnected && c.connGeneration.Load() == generation && c.events != nil && c.events.onMessage != nil {
		handler := c.events.onMessage
		done = c.queueData(func() {
			handler(MessageEvent{Data: msg.Data})
		})
	}
	c.mu.Unlock()
	c.waitEvent(done)
	return nil
}

// updateSubscriptionPushID updates the channel compaction registry for sub:
// removes the old numeric ID mapping (only if it still points to this
// subscription) and registers the new one. Either ID may be 0 meaning
// "no mapping". Safe to call while holding sub.mu — subsByIDMu is a leaf lock.
func (c *Client) updateSubscriptionPushID(sub *Subscription, oldID, newID int64) {
	c.subsByIDMu.Lock()
	defer c.subsByIDMu.Unlock()
	if oldID > 0 && c.subsByID[oldID] == sub {
		delete(c.subsByID, oldID)
	}
	if newID > 0 {
		c.subsByID[newID] = sub
	}
}

func (c *Client) handlePush(t transport, generation int64, push *protocol.Push) {
	channel := push.Channel
	var sub *Subscription
	var ok bool
	if push.Id > 0 {
		// Channel compaction: the push carries a numeric channel ID instead of
		// the channel name. Only client-side subscriptions negotiate compaction,
		// so an unknown ID can be dropped without consulting server-side subs.
		c.subsByIDMu.RLock()
		sub, ok = c.subsByID[push.Id]
		c.subsByIDMu.RUnlock()
	} else {
		c.mu.RLock()
		sub, ok = c.subs[channel]
		_, serverSide := c.serverSubs[channel]
		c.mu.RUnlock()
		// The server allows one subscription per channel. While a server-side one
		// has it, pushes belong to that one, unless the client-side one is
		// subscribed: the application may only keep an object for the channel.
		if ok && (serverSide || push.Subscribe != nil) && sub.State() != SubStateSubscribed {
			ok = false
		}
	}
	switch {
	case push.Message != nil:
		_ = c.handleMessage(generation, push.Message)
	case push.Unsubscribe != nil:
		if !ok {
			c.handleServerUnsub(generation, channel, push.Unsubscribe)
			return
		}
		sub.handleUnsubscribe(generation, push.Unsubscribe)
	case push.Pub != nil:
		if !ok {
			if push.Id > 0 {
				return // Compacted push with unknown ID (e.g. already unsubscribed) — drop.
			}
			c.handleServerPublication(generation, channel, push.Pub)
			return
		}
		sub.handlePublication(generation, push.Pub)
	case push.Join != nil:
		if !ok {
			if push.Id > 0 {
				return // Compacted push with unknown ID — drop.
			}
			c.handleServerJoin(generation, channel, push.Join)
			return
		}
		sub.handleJoin(generation, push.Join.Info)
	case push.Leave != nil:
		if !ok {
			if push.Id > 0 {
				return // Compacted push with unknown ID — drop.
			}
			c.handleServerLeave(generation, channel, push.Leave)
			return
		}
		sub.handleLeave(generation, push.Leave.Info)
	case push.Subscribe != nil:
		if ok {
			// Client-side subscription exists.
			return
		}
		c.handleServerSub(generation, channel, push.Subscribe)
		return
	case push.Disconnect != nil:
		code := push.Disconnect.Code
		reconnect := reconnectAfter(code)
		// Tied to the transport the push came on, like a close of that
		// transport: it must not end a newer connection.
		c.handleTransportDisconnect(t, &disconnect{Code: code, Reason: push.Disconnect.Reason, Reconnect: reconnect})
	default:
	}
}

func (c *Client) handleServerPublication(generation int64, channel string, pub *protocol.Publication) {
	c.mu.Lock()
	serverSub, ok := c.serverSubs[channel]
	// The connection may have ended since the push was read.
	if !ok || c.state != StateConnected || c.connGeneration.Load() != generation {
		c.mu.Unlock()
		return
	}
	if serverSub.Recoverable && pub.Offset > 0 {
		serverSub.Offset = pub.Offset
		// The epoch of a channel that had no stream at subscribe time comes
		// with its first publication, always together with the offset it
		// belongs to.
		if pub.Epoch != "" {
			serverSub.Epoch = pub.Epoch
		}
	}
	// Queued in this lock hold (see queueEvent).
	var done chan struct{}
	if c.events != nil && c.events.onServerPublication != nil {
		handler := c.events.onServerPublication
		done = c.queueData(func() {
			handler(ServerPublicationEvent{Channel: channel, Publication: pubFromProto(pub)})
		})
	}
	c.mu.Unlock()
	c.waitEvent(done)
}

func (c *Client) handleServerJoin(generation int64, channel string, join *protocol.Join) {
	c.mu.Lock()
	_, ok := c.serverSubs[channel]
	// The connection may have ended since the push was read.
	if !ok || c.state != StateConnected || c.connGeneration.Load() != generation {
		c.mu.Unlock()
		return
	}
	var done chan struct{}
	if c.events != nil && c.events.onServerJoin != nil {
		handler := c.events.onServerJoin
		done = c.queueData(func() {
			handler(ServerJoinEvent{Channel: channel, ClientInfo: infoFromProto(join.Info)})
		})
	}
	c.mu.Unlock()
	c.waitEvent(done)
}

func (c *Client) handleServerLeave(generation int64, channel string, leave *protocol.Leave) {
	c.mu.Lock()
	_, ok := c.serverSubs[channel]
	// The connection may have ended since the push was read.
	if !ok || c.state != StateConnected || c.connGeneration.Load() != generation {
		c.mu.Unlock()
		return
	}
	var done chan struct{}
	if c.events != nil && c.events.onServerLeave != nil {
		handler := c.events.onServerLeave
		done = c.queueData(func() {
			handler(ServerLeaveEvent{Channel: channel, ClientInfo: infoFromProto(leave.Info)})
		})
	}
	c.mu.Unlock()
	c.waitEvent(done)
}

func (c *Client) handleServerSub(generation int64, channel string, sub *protocol.Subscribe) {
	c.mu.Lock()
	_, ok := c.serverSubs[channel]
	// The connection may have ended since the push was read.
	if ok || c.state != StateConnected || c.connGeneration.Load() != generation {
		c.mu.Unlock()
		return
	}
	c.serverSubs[channel] = &serverSub{
		Offset:      sub.Offset,
		Epoch:       sub.Epoch,
		Recoverable: sub.Recoverable,
	}

	var handler ServerSubscribedHandler
	if c.events != nil && c.events.onServerSubscribe != nil {
		handler = c.events.onServerSubscribe
	}
	var done chan struct{}
	if handler != nil {
		done = c.queueEvent(func() {
			ev := ServerSubscribedEvent{
				Channel:     channel,
				Positioned:  sub.GetPositioned(),
				Recoverable: sub.GetRecoverable(),
				Data:        sub.GetData(),
			}
			if ev.Positioned || ev.Recoverable {
				ev.StreamPosition = &StreamPosition{
					Epoch:  sub.GetEpoch(),
					Offset: sub.GetOffset(),
				}
			}
			handler(ev)
		})
	}
	c.mu.Unlock()
	c.waitEvent(done)
}

func (c *Client) handleServerUnsub(generation int64, channel string, _ *protocol.Unsubscribe) {
	c.mu.Lock()
	_, ok := c.serverSubs[channel]
	// The connection may have ended since the push was read.
	if !ok || c.state != StateConnected || c.connGeneration.Load() != generation {
		c.mu.Unlock()
		return
	}
	delete(c.serverSubs, channel)
	var done chan struct{}
	if c.events != nil && c.events.onServerUnsubscribed != nil {
		handler := c.events.onServerUnsubscribed
		done = c.queueEvent(func() {
			handler(ServerUnsubscribedEvent{Channel: channel})
		})
	}
	c.mu.Unlock()
	c.waitEvent(done)
}

func (c *Client) getReconnectDelay() time.Duration {
	return c.reconnectStrategy.timeBeforeNextAttempt(c.reconnectAttempts)
}

func (c *Client) startReconnecting() error {
	return c.startReconnectingIf(nil)
}

// startReconnectingIf is startReconnecting when current (nil means always),
// checked in the same lock hold as the connecting state, reports true: a
// transition to connecting must not start an attempt once a Disconnect() and a
// Connect() meanwhile have started a newer one.
func (c *Client) startReconnectingIf(current func() bool) error {
	c.mu.Lock()
	c.round++
	round := c.round
	if c.state != StateConnecting || (current != nil && !current()) {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "not in connecting state, no need to reconnect", map[string]string{
				"state": string(c.state),
			})
		}
		c.mu.Unlock()
		return nil
	}
	// A new attempt supersedes an attempt still in progress: that one stops at
	// its next check, and its transport is closed here.
	c.connectAttempt++
	attempt := c.connectAttempt
	if c.transport != nil {
		_ = c.transport.Close()
		c.setTransportLocked(nil)
	}
	c.mu.Unlock()

	// The token comes first, as in other SDKs: no connection is open while the
	// application's GetToken runs. With the dial first, an attempt abandoned
	// meanwhile (Disconnect, maybe followed by Connect) kept its connection open
	// until GetToken returned, and Centrifugo closes a connection that sends no
	// connect command for a while, so a slow GetToken failed the attempt. A token
	// set with SetToken during the dial is still used: the connect command takes
	// it after the dial.
	c.mu.Lock()
	refreshRequired := c.refreshRequired
	token := c.token
	getTokenFunc := c.config.GetToken
	c.mu.Unlock()

	if refreshRequired || (token == "" && getTokenFunc != nil) {
		// Try to refresh token.
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "refreshing token", nil)
		}
		newToken, err := c.refreshToken()
		if err != nil {
			if errors.Is(err, ErrUnauthorized) {
				if c.logLevelEnabled(LogLevelDebug) {
					c.log(LogLevelDebug, "unauthorized error, move to disconnected", nil)
				}
				// Without GetToken the application can set a token when the
				// configuration error is reported: SetToken clears refreshRequired,
				// and the attempt connects with that token below.
				disconnected := c.moveToDisconnectedIf(func() bool {
					return c.isCurrentAttemptLocked(attempt) && (getTokenFunc != nil || c.refreshRequired)
				}, &disconnect{Code: disconnectedUnauthorized, Reason: "unauthorized"})
				if disconnected || getTokenFunc != nil {
					return nil
				}
			} else {
				if c.logLevelEnabled(LogLevelDebug) {
					c.log(LogLevelDebug, "error refreshing token", map[string]string{
						"error": err.Error(),
					})
				}
				c.handleError(RefreshError{err})
				c.mu.Lock()
				if !c.isCurrentAttemptLocked(attempt) {
					if c.logLevelEnabled(LogLevelDebug) {
						c.log(LogLevelDebug, "connect attempt is not current anymore, no need to continue", map[string]string{
							"state": string(c.state),
						})
					}
					c.mu.Unlock()
					return nil
				}
				c.scheduleReconnectLocked()
				c.mu.Unlock()
				return err
			}
		} else {
			c.mu.Lock()
			if !c.isCurrentAttemptLocked(attempt) {
				// Disconnect (and maybe SetToken and Connect) was called while the
				// token was requested: the token belongs to an attempt that was
				// abandoned and must not replace the current one.
				if c.logLevelEnabled(LogLevelDebug) {
					c.log(LogLevelDebug, "got token, but connect attempt is not current anymore", map[string]string{
						"state": string(c.state),
					})
				}
				c.mu.Unlock()
				return nil
			}
			c.token = newToken
			// The token is kept for the next attempts, also when this one fails before
			// the server saw it.
			c.refreshRequired = false
			c.mu.Unlock()
		}
	}

	c.mu.Lock()
	endpoint := c.transportEndpointLocked(round)
	c.mu.Unlock()
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "creating new transport", map[string]string{
			"transport": string(endpoint.Transport),
		})
	}
	t, err := c.newTransport(endpoint)
	if err != nil {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "error creating new transport", map[string]string{
				"error": err.Error(),
			})
		}
		c.handleError(TransportError{err})
		c.mu.Lock()
		if !c.isCurrentAttemptLocked(attempt) {
			if c.logLevelEnabled(LogLevelDebug) {
				c.log(LogLevelDebug, "connect attempt is not current anymore, no need to reconnect", map[string]string{
					"state": string(c.state),
				})
			}
			c.mu.Unlock()
			return nil
		}
		c.attemptFailedLocked(nil)
		c.scheduleReconnectLocked()
		c.mu.Unlock()
		return err
	}
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "new transport created", nil)
	}

	c.mu.Lock()
	if !c.isCurrentAttemptLocked(attempt) {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connect attempt is not current anymore, no need to reconnect", map[string]string{
				"state": string(c.state),
			})
		}
		_ = t.Close()
		c.mu.Unlock()
		return nil
	}
	if t.reachedServer() {
		c.transportReached = true
	}
	// The token the connect command below carries, see the handling of a token
	// expired error.
	connectToken := c.token
	disconnectCh := make(chan struct{})
	c.receive = make(chan []byte, 64)
	c.disconnectedCh = disconnectCh

	go c.reader(t, disconnectCh)
	if c.logLevelEnabled(LogLevelDebug) {
		c.log(LogLevelDebug, "started reader loop, sending connect frame", nil)
	}
	// Why the attempt failed after the connect command was sent. Guarded by mu.
	var connectErr error
	err = c.sendConnect(t, func(res *protocol.ConnectResult, err error) {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connect result received", nil)
		}
		c.mu.Lock()
		if !c.isCurrentAttemptLocked(attempt) {
			if c.logLevelEnabled(LogLevelDebug) {
				c.log(LogLevelDebug, "connect attempt is not current anymore, no need to continue", map[string]string{
					"state": string(c.state),
				})
			}
			c.mu.Unlock()
			_ = t.Close()
			return
		}
		if err != nil {
			if c.logLevelEnabled(LogLevelDebug) {
				c.log(LogLevelDebug, "connect error", map[string]string{
					"error": err.Error(),
				})
			}
			// The transport of this attempt won't be used: its close must not be
			// handled as a disconnect of the client. It's closed before the error
			// is reported, because Connect may wait for it in an event handler, or
			// with a lock held that the error handler needs.
			connectErr = err
			// Before the error is reported: its handler may disconnect, and a later
			// Connect must not send the expired token again. Without GetToken only the
			// application can replace it: a SetToken while this connect was pending
			// already did, and one from the handler clears refreshRequired.
			if isTokenExpiredError(err) && (c.config.GetToken != nil || c.token == connectToken) {
				c.refreshRequired = true
			}
			c.attemptFailedLocked(t)
			c.setTransportLocked(nil)
			c.mu.Unlock()
			_ = t.Close()
			c.handleError(ConnectError{err})
			if isTokenExpiredError(err) {
				c.mu.Lock()
				defer c.mu.Unlock()
				if !c.isCurrentAttemptLocked(attempt) {
					if c.logLevelEnabled(LogLevelDebug) {
						c.log(LogLevelDebug, "connect attempt is not current anymore, no need to continue", map[string]string{
							"state": string(c.state),
						})
					}
					return
				}
				c.scheduleReconnectLocked()
				return
			} else if isServerError(err) && !isTemporaryError(err) {
				var serverError *Error
				if errors.As(err, &serverError) {
					if c.logLevelEnabled(LogLevelDebug) {
						c.log(LogLevelDebug, "server error, move to disconnected", map[string]string{
							"code":    strconv.Itoa(int(serverError.Code)),
							"message": serverError.Message,
						})
					}
					// Closing the transport above can take up to a second: a
					// Disconnect and Connect meanwhile start a newer attempt.
					c.moveToDisconnectedIf(func() bool { return c.isCurrentAttemptLocked(attempt) }, &disconnect{Code: serverError.Code, Reason: serverError.Message})
				} else {
					// Should not happen, but just in case.
					if c.logLevelEnabled(LogLevelDebug) {
						c.log(LogLevelDebug, "not a server error", map[string]string{
							"error": err.Error(),
						})
					}
				}
				return
			} else {
				c.mu.Lock()
				defer c.mu.Unlock()
				if !c.isCurrentAttemptLocked(attempt) {
					if c.logLevelEnabled(LogLevelDebug) {
						c.log(LogLevelDebug, "connect attempt is not current anymore, no need to continue", map[string]string{
							"state": string(c.state),
						})
					}
					return
				}
				c.scheduleReconnectLocked()
				return
			}
		}
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connect ok, move to connected", map[string]string{
				"client_id": res.Client,
			})
		}
		c.setStateLocked(StateConnected)
		c.connectedAt = time.Now()
		c.transportReached = true

		if res.Expires {
			c.scheduleRefreshLocked(time.Duration(res.Ttl) * time.Second)
		}
		c.resolveConnectFutures(nil)
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "resolved connect futures", nil)
		}
		var connected chan struct{}
		if c.events != nil && c.events.onConnected != nil {
			handler := c.events.onConnected
			ev := ConnectedEvent{
				ClientID:  res.Client,
				Version:   res.Version,
				Data:      res.Data,
				Transport: t.transportType(),
			}
			connected = c.queueEvent(func() {
				handler(ev)
			})
		}
		c.mu.Unlock()
		c.waitEvent(connected)
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connected event called", nil)
		}

		var subscribeHandler ServerSubscribedHandler
		if c.events != nil && c.events.onServerSubscribe != nil {
			subscribeHandler = c.events.onServerSubscribe
		}

		var publishHandler ServerPublicationHandler
		if c.events != nil && c.events.onServerPublication != nil {
			publishHandler = c.events.onServerPublication
		}

		for channel, subRes := range res.Subs {
			c.mu.Lock()
			if !c.isConnectedAttemptLocked(attempt) {
				// A handler tore this connection down, and a newer connection may
				// have stored its own server-side subscriptions since: this reply
				// changes nothing more. Recovered publications not delivered are
				// recovered on the next connect from the positions kept.
				c.mu.Unlock()
				break
			}
			sub, ok := c.serverSubs[channel]
			if ok {
				// A reply without a position keeps the one already known, as for
				// client-side subscriptions (see Subscription.moveToSubscribed).
				if subRes.Offset > 0 || subRes.Epoch != "" {
					sub.Epoch = subRes.Epoch
					if len(subRes.Publications) == 0 {
						sub.Offset = subRes.Offset
					}
				}
				sub.Recoverable = subRes.Recoverable
			} else {
				sub = &serverSub{
					Epoch:       subRes.Epoch,
					Offset:      subRes.Offset,
					Recoverable: subRes.Recoverable,
				}
			}
			c.serverSubs[channel] = sub

			var last chan struct{}
			if subscribeHandler != nil {
				last = c.queueEvent(func() {
					ev := ServerSubscribedEvent{
						Channel:       channel,
						Data:          subRes.GetData(),
						Recovered:     subRes.GetRecovered(),
						WasRecovering: subRes.GetWasRecovering(),
						Positioned:    subRes.GetPositioned(),
						Recoverable:   subRes.GetRecoverable(),
					}
					if ev.Positioned || ev.Recoverable {
						ev.StreamPosition = &StreamPosition{
							Epoch:  subRes.GetEpoch(),
							Offset: subRes.GetOffset(),
						}
					}
					subscribeHandler(ev)
				})
			}
			if len(subRes.Publications) > 0 {
				last = c.queueEvent(func() {
					for _, pub := range subRes.Publications {
						c.mu.Lock()
						sub, ok := c.serverSubs[channel]
						if !ok || !c.isConnectedAttemptLocked(attempt) {
							c.mu.Unlock()
							return
						}
						if pub.Offset > 0 {
							sub.Offset = pub.Offset
							if pub.Epoch != "" {
								sub.Epoch = pub.Epoch
							}
						}
						c.mu.Unlock()
						if publishHandler != nil {
							publishHandler(ServerPublicationEvent{Channel: channel, Publication: pubFromProto(pub)})
						}
					}
				})
			}
			c.mu.Unlock()
			c.waitEvent(last)
		}
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connect server-side subscriptions processed", nil)
		}

		// Server-side subscriptions not present in connect reply are gone: remove
		// them so they are not recovered on next connect and a later subscribe
		// push for the same channel is not ignored.
		c.mu.Lock()
		if !c.isConnectedAttemptLocked(attempt) {
			c.mu.Unlock()
			return
		}
		var serverUnsubscribedHandler ServerUnsubscribedHandler
		if c.events != nil && c.events.onServerUnsubscribed != nil {
			serverUnsubscribedHandler = c.events.onServerUnsubscribed
		}
		var unsubscribed chan struct{}
		for ch := range c.serverSubs {
			if _, ok := res.Subs[ch]; !ok {
				delete(c.serverSubs, ch)
				if serverUnsubscribedHandler != nil {
					unsubscribed = c.queueEvent(func() {
						serverUnsubscribedHandler(ServerUnsubscribedEvent{Channel: ch})
					})
				}
			}
		}
		c.mu.Unlock()
		c.waitEvent(unsubscribed)
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connect server-side unsubscriptions processed", nil)
		}

		c.mu.Lock()
		defer c.mu.Unlock()
		// Successfully connected – can reset reconnect attempts. Over HTTP
		// streaming only when the connection ends, if commands got through too.
		if t.worksBothWays() {
			c.reconnectAttempts = 0
			if c.logLevelEnabled(LogLevelDebug) {
				c.log(LogLevelDebug, "reset reconnect attempts counter", nil)
			}
		}

		if c.state != StateConnected || c.connectAttempt != attempt {
			if c.logLevelEnabled(LogLevelDebug) {
				c.log(LogLevelDebug, "not in connected state, no need to continue", map[string]string{
					"state": string(c.state),
				})
			}
			return
		}

		if res.Ping > 0 {
			if c.logLevelEnabled(LogLevelDebug) {
				c.log(LogLevelDebug, "start waiting server ping", map[string]string{
					"ping": strconv.Itoa(int(res.Ping)),
				})
			}
			c.sendPong = res.Pong
			go c.waitServerPing(t, disconnectCh, res.Ping)
		}
		c.resubscribe()
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "client-side subscriptions resubscribe called", nil)
		}
	})
	if err != nil {
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "error sending connect frame", map[string]string{
				"error": err.Error(),
			})
		}
		_ = t.Close()
		c.attemptFailedLocked(t)
		c.scheduleReconnectLocked()
	} else {
		// Only now other commands may use the transport: the server closes a
		// connection whose first frame isn't connect. What the reader does with
		// t waits for the lock held here.
		c.setTransportLocked(t)
		if c.logLevelEnabled(LogLevelDebug) {
			c.log(LogLevelDebug, "connect frame successfully sent", nil)
		}
	}
	c.mu.Unlock()
	if err != nil {
		c.handleError(ConnectError{err})
		return err
	}
	// Failures are handled elsewhere, this only returns them from Connect.
	err = t.waitOpen()
	if errors.Is(err, errTransportClosed) {
		// The client closed it: nil after a Disconnect, as when that comes
		// during a dial.
		c.mu.Lock()
		err = connectErr
		c.mu.Unlock()
	}
	return err
}

func (c *Client) startConnecting() error {
	c.mu.Lock()
	if c.state == StateClosed {
		c.mu.Unlock()
		return ErrClientClosed
	}
	if c.state == StateConnected || c.state == StateConnecting {
		c.mu.Unlock()
		return nil
	}
	if c.closeCh == nil {
		c.closeCh = make(chan struct{})
	}
	c.setStateLocked(StateConnecting)
	// The network may be another one now: start from the main endpoint.
	c.transportIndex = 0
	c.transportReached = false
	c.triedAll = false
	c.nextTransportNow = false
	c.reconnectAttempts = 0
	c.badDataAttempts = 0
	attempt := c.connectAttempt
	var connecting chan struct{}
	if c.events != nil && c.events.onConnecting != nil {
		handler := c.events.onConnecting
		connecting = c.queueEvent(func() {
			handler(ConnectingEvent{Code: connectingConnectCalled, Reason: "connect called"})
		})
	}
	c.mu.Unlock()

	connect := func() error {
		c.waitEvent(connecting)
		return c.startReconnectingIf(func() bool { return c.connectAttempt == attempt })
	}
	if len(c.config.Fallbacks) > 0 {
		// A failure of the first transport says nothing yet.
		if c.eventQueue.inDispatch() {
			// Called from an event handler, which may wait for the connection.
			connecting = nil
		}
		go func() { _ = connect() }()
		return nil
	}
	return connect()
}

func (c *Client) resubscribe() {
	for _, sub := range c.subs {
		sub.resubscribe()
	}
}

func isTokenExpiredError(err error) bool {
	if e, ok := err.(*Error); ok && e.Code == 109 {
		return true
	}
	return false
}

func isServerError(err error) bool {
	if _, ok := err.(*Error); ok {
		return true
	}
	return false
}

func isTemporaryError(err error) bool {
	if e, ok := err.(*Error); ok && e.Temporary {
		return true
	}
	return false
}

func (c *Client) refreshToken() (string, error) {
	handler := c.config.GetToken
	if handler == nil {
		c.handleError(ConfigurationError{Err: errors.New("GetToken must be set to handle expired token")})
		return "", ErrUnauthorized
	}
	return handler(ConnectionTokenEvent{})
}

// sendRefresh refreshes the connection token for the connected session with the
// given generation. It stops as soon as that session has ended: continued on a
// newer connection it would run next to that connection's own refresh, and its
// token could replace one set with SetToken in the meantime.
func (c *Client) sendRefresh(generation int64) {
	if !c.isRefreshCurrent(generation) {
		return
	}
	token, err := c.refreshToken()
	if !c.isRefreshCurrent(generation) {
		return
	}
	if err != nil {
		if errors.Is(err, ErrUnauthorized) {
			c.moveToDisconnectedIf(func() bool { return c.isRefreshCurrentLocked(generation) }, &disconnect{Code: disconnectedUnauthorized, Reason: "unauthorized"})
			return
		}
		c.handleError(RefreshError{err})
		c.mu.Lock()
		defer c.mu.Unlock()
		c.handleRefreshError(generation)
		return
	}
	if token == "" {
		// Like centrifuge-js: an empty token from GetToken during refresh means
		// the client may not stay connected.
		c.moveToDisconnectedIf(func() bool { return c.isRefreshCurrentLocked(generation) }, &disconnect{Code: disconnectedUnauthorized, Reason: "unauthorized"})
		return
	}
	c.mu.Lock()
	if !c.isRefreshCurrentLocked(generation) {
		c.mu.Unlock()
		return
	}
	c.token = token
	c.mu.Unlock()

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	params := &protocol.RefreshRequest{
		Token: token,
	}
	cmd.Refresh = params

	_ = c.sendAsync(cmd, func(r *protocol.Reply, err error) {
		if !c.isRefreshCurrent(generation) {
			// E.g. failed with ErrClientDisconnected by the teardown of the
			// connection the refresh was sent on.
			return
		}
		if err != nil {
			c.handleError(RefreshError{err})
			c.mu.Lock()
			defer c.mu.Unlock()
			c.handleRefreshError(generation)
			return
		}
		if r.Error != nil {
			if r.Error.Temporary {
				// Must not hold c.mu here: handleError takes c.mu to reach the
				// callback queue and waits for the OnError handler to run.
				c.handleError(RefreshError{errorFromProto(r.Error)})
				c.mu.Lock()
				defer c.mu.Unlock()
				c.handleRefreshError(generation)
			} else {
				c.moveToDisconnectedIf(func() bool { return c.isRefreshCurrentLocked(generation) }, &disconnect{Code: r.Error.Code, Reason: r.Error.Message})
			}
			return
		}
		expires := r.Refresh.Expires
		ttl := r.Refresh.Ttl
		if expires {
			c.mu.Lock()
			if c.isRefreshCurrentLocked(generation) {
				c.scheduleRefreshLocked(time.Duration(ttl) * time.Second)
			}
			c.mu.Unlock()
		}
	})
}

// Lock must be held outside.
func (c *Client) handleRefreshError(generation int64) {
	if !c.isRefreshCurrentLocked(generation) {
		return
	}
	c.scheduleRefreshLocked(10 * time.Second)
}

// scheduleRefreshLocked arms the connection token refresh for the current
// connected session, replacing a refresh armed before. Lock must be held
// outside.
func (c *Client) scheduleRefreshLocked(delay time.Duration) {
	// A ttl of 0 (the token expires in the current second) must not make
	// refreshes run in a loop.
	if delay < time.Second {
		delay = time.Second
	}
	if c.refreshTimer != nil {
		c.refreshTimer.Stop()
	}
	generation := c.connGeneration.Load()
	c.refreshTimer = time.AfterFunc(delay, func() {
		c.sendRefresh(generation)
	})
}

// isRefreshCurrent reports whether the connected session with the given
// generation is still the current one.
func (c *Client) isRefreshCurrent(generation int64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isRefreshCurrentLocked(generation)
}

// Lock must be held outside.
func (c *Client) isRefreshCurrentLocked(generation int64) bool {
	return c.state == StateConnected && c.connGeneration.Load() == generation
}

func (c *Client) sendSubRefresh(channel string, token string, fn func(*protocol.SubRefreshResult, error)) {
	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	params := &protocol.SubRefreshRequest{
		Channel: channel,
		Token:   token,
	}
	cmd.SubRefresh = params

	_ = c.sendAsync(cmd, func(r *protocol.Reply, err error) {
		if err != nil {
			fn(nil, err)
			return
		}
		if r.Error != nil {
			fn(nil, errorFromProto(r.Error))
			return
		}
		fn(r.SubRefresh, nil)
	})
}

// sendConnect writes the connect command to t, before t becomes the client's
// current transport.
func (c *Client) sendConnect(t transport, fn func(*protocol.ConnectResult, error)) error {
	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}

	req := &protocol.ConnectRequest{}
	req.Token = c.token
	c.sentToken = c.token
	req.Name = c.config.Name
	req.Version = c.config.Version
	req.Data = c.data

	if len(c.serverSubs) > 0 {
		subs := make(map[string]*protocol.SubscribeRequest)
		for channel, serverSub := range c.serverSubs {
			if !serverSub.Recoverable {
				continue
			}
			subs[channel] = &protocol.SubscribeRequest{
				Recover: true,
				Epoch:   serverSub.Epoch,
				Offset:  serverSub.Offset,
			}
		}
		req.Subs = subs
	}
	cmd.Connect = req

	return c.sendAsyncOn(t, cmd, func(reply *protocol.Reply, err error) {
		if err != nil {
			fn(nil, err)
			return
		}
		if reply.Error != nil {
			fn(nil, errorFromProto(reply.Error))
			return
		}
		fn(reply.Connect, nil)
	})
}

type StreamPosition struct {
	Offset uint64
	Epoch  string
}

func (c *Client) sendSubscribe(
	channel string, data []byte, recover bool, streamPos StreamPosition, token string,
	positioned bool, recoverable bool, joinLeave bool, deltaType DeltaType, tagsFilter *FilterNode, flag int64,
	fn func(res *protocol.SubscribeResult, err error),
) error {
	params := &protocol.SubscribeRequest{
		Channel: channel,
	}

	if recover {
		params.Recover = true
		if streamPos.Offset > 0 {
			params.Offset = streamPos.Offset
		}
		params.Epoch = streamPos.Epoch
	}
	params.Token = token
	params.Data = data
	params.Positioned = positioned
	params.Recoverable = recoverable
	params.JoinLeave = joinLeave
	params.Flag = flag

	if deltaType != DeltaTypeNone {
		params.Delta = string(deltaType)
	}

	if tagsFilter != nil {
		params.Tf = tagsFilter.node
	}

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	cmd.Subscribe = params

	return c.sendAsync(cmd, func(reply *protocol.Reply, err error) {
		if err != nil {
			fn(nil, err)
			return
		}
		if reply.Error != nil {
			fn(nil, errorFromProto(reply.Error))
			return
		}
		fn(reply.Subscribe, nil)
	})
}

func (c *Client) nextFutureID() uint64 {
	return atomic.AddUint64(&c.futureID, 1)
}

type connectFuture struct {
	fn      func(error)
	closeCh chan struct{}
}

func newConnectFuture(fn func(error)) connectFuture {
	return connectFuture{fn: fn, closeCh: make(chan struct{})}
}

// lock must be held outside.
func (c *Client) resolveConnectFutures(err error) {
	for _, fut := range c.connectFutures {
		fut.fn(err)
		close(fut.closeCh)
	}
	c.connectFutures = make(map[uint64]connectFuture)
}

func (c *Client) onConnect(fn func(err error)) {
	c.mu.Lock()
	switch c.state {
	case StateConnected:
		c.mu.Unlock()
		fn(nil)
	case StateDisconnected:
		c.mu.Unlock()
		fn(ErrClientDisconnected)
	case StateClosed:
		c.mu.Unlock()
		fn(ErrClientClosed)
	default:
		defer c.mu.Unlock()
		id := c.nextFutureID()
		fut := newConnectFuture(fn)
		c.connectFutures[id] = fut
		go func() {
			select {
			case <-fut.closeCh:
			case <-time.After(c.config.ReadTimeout):
				c.mu.Lock()
				defer c.mu.Unlock()
				fut, ok := c.connectFutures[id]
				if !ok {
					return
				}
				delete(c.connectFutures, id)
				fut.fn(ErrTimeout)
			}
		}()
	}
}

// PublishResult contains the result of publish.
type PublishResult struct{}

// Publish data into channel.
func (c *Client) Publish(ctx context.Context, channel string, data []byte) (PublishResult, error) {
	if c.isClosed() {
		return PublishResult{}, ErrClientClosed
	}
	resCh := make(chan PublishResult, 1)
	errCh := make(chan error, 1)
	c.publish(ctx, channel, data, func(result PublishResult, err error) {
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

func (c *Client) publish(ctx context.Context, channel string, data []byte, fn func(PublishResult, error)) {
	c.onConnect(func(err error) {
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
		c.sendPublish(channel, data, fn)
	})
}

func (c *Client) sendPublish(channel string, data []byte, fn func(PublishResult, error)) {
	params := &protocol.PublishRequest{
		Channel: channel,
		Data:    protocol.Raw(data),
	}

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	cmd.Publish = params
	err := c.sendAsync(cmd, func(r *protocol.Reply, err error) {
		if err != nil {
			fn(PublishResult{}, err)
			return
		}
		if r.Error != nil {
			fn(PublishResult{}, errorFromProto(r.Error))
			return
		}
		fn(PublishResult{}, nil)
	})
	if err != nil {
		fn(PublishResult{}, err)
	}
}

// HistoryResult contains the result of history op.
type HistoryResult struct {
	Publications []Publication
	Offset       uint64
	Epoch        string
}

// History for a channel without being subscribed.
func (c *Client) History(ctx context.Context, channel string, opts ...HistoryOption) (HistoryResult, error) {
	if c.isClosed() {
		return HistoryResult{}, ErrClientClosed
	}
	resCh := make(chan HistoryResult, 1)
	errCh := make(chan error, 1)
	historyOpts := &HistoryOptions{}
	for _, opt := range opts {
		opt(historyOpts)
	}
	c.history(ctx, channel, *historyOpts, func(result HistoryResult, err error) {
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

func (c *Client) history(ctx context.Context, channel string, opts HistoryOptions, fn func(HistoryResult, error)) {
	c.onConnect(func(err error) {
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
		c.sendHistory(channel, opts, fn)
	})
}

func (c *Client) sendHistory(channel string, opts HistoryOptions, fn func(HistoryResult, error)) {
	params := &protocol.HistoryRequest{
		Channel: channel,
		Limit:   opts.Limit,
		Reverse: opts.Reverse,
	}
	if opts.Since != nil {
		params.Since = &protocol.StreamPosition{
			Offset: opts.Since.Offset,
			Epoch:  opts.Since.Epoch,
		}
	}

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	cmd.History = params

	err := c.sendAsync(cmd, func(r *protocol.Reply, err error) {
		if err != nil {
			fn(HistoryResult{}, err)
			return
		}
		if r.Error != nil {
			fn(HistoryResult{}, errorFromProto(r.Error))
			return
		}

		publications := r.History.Publications
		offset := r.History.Offset
		epoch := r.History.Epoch

		pubs := make([]Publication, len(publications))
		for i, m := range publications {
			pubs[i] = pubFromProto(m)
		}
		fn(HistoryResult{
			Publications: pubs,
			Offset:       offset,
			Epoch:        epoch,
		}, nil)
	})
	if err != nil {
		fn(HistoryResult{}, err)
		return
	}
}

// PresenceResult contains the result of presence op.
type PresenceResult struct {
	Clients map[string]ClientInfo
}

// Presence for a channel without being subscribed.
func (c *Client) Presence(ctx context.Context, channel string) (PresenceResult, error) {
	if c.isClosed() {
		return PresenceResult{}, ErrClientClosed
	}
	resCh := make(chan PresenceResult, 1)
	errCh := make(chan error, 1)
	c.presence(ctx, channel, func(result PresenceResult, err error) {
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

func (c *Client) presence(ctx context.Context, channel string, fn func(PresenceResult, error)) {
	c.onConnect(func(err error) {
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
		c.sendPresence(channel, fn)
	})
}

func (c *Client) sendPresence(channel string, fn func(PresenceResult, error)) {
	params := &protocol.PresenceRequest{
		Channel: channel,
	}

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	cmd.Presence = params

	err := c.sendAsync(cmd, func(r *protocol.Reply, err error) {
		if err != nil {
			fn(PresenceResult{}, err)
			return
		}
		if r.Error != nil {
			fn(PresenceResult{}, errorFromProto(r.Error))
			return
		}

		p := make(map[string]ClientInfo)

		for uid, info := range r.Presence.Presence {
			p[uid] = infoFromProto(info)
		}
		fn(PresenceResult{Clients: p}, nil)
	})
	if err != nil {
		fn(PresenceResult{}, err)
	}
}

// PresenceStats represents short presence information.
type PresenceStats struct {
	NumClients int
	NumUsers   int
}

// PresenceStatsResult wraps presence stats.
type PresenceStatsResult struct {
	PresenceStats
}

// PresenceStats for a channel without being subscribed.
func (c *Client) PresenceStats(ctx context.Context, channel string) (PresenceStatsResult, error) {
	if c.isClosed() {
		return PresenceStatsResult{}, ErrClientClosed
	}
	resCh := make(chan PresenceStatsResult, 1)
	errCh := make(chan error, 1)
	c.presenceStats(ctx, channel, func(result PresenceStatsResult, err error) {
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

func (c *Client) presenceStats(ctx context.Context, channel string, fn func(PresenceStatsResult, error)) {
	c.onConnect(func(err error) {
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
		c.sendPresenceStats(channel, fn)
	})
}

func (c *Client) sendPresenceStats(channel string, fn func(PresenceStatsResult, error)) {
	params := &protocol.PresenceStatsRequest{
		Channel: channel,
	}

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	cmd.PresenceStats = params

	err := c.sendAsync(cmd, func(r *protocol.Reply, err error) {
		if err != nil {
			fn(PresenceStatsResult{}, err)
			return
		}
		if r.Error != nil {
			fn(PresenceStatsResult{}, errorFromProto(r.Error))
			return
		}
		fn(PresenceStatsResult{PresenceStats{
			NumClients: int(r.PresenceStats.NumClients),
			NumUsers:   int(r.PresenceStats.NumUsers),
		}}, nil)
	})
	if err != nil {
		fn(PresenceStatsResult{}, err)
		return
	}
}

type UnsubscribeResult struct{}

func (c *Client) sendUnsubscribe(t transport, channel string, fn func(UnsubscribeResult, error)) {
	params := &protocol.UnsubscribeRequest{
		Channel: channel,
	}

	cmd := &protocol.Command{
		Id: c.nextCmdID(),
	}
	cmd.Unsubscribe = params

	err := c.sendAsyncOn(t, cmd, func(r *protocol.Reply, err error) {
		if err != nil {
			fn(UnsubscribeResult{}, err)
			return
		}
		if r.Error != nil {
			fn(UnsubscribeResult{}, errorFromProto(r.Error))
			return
		}
		fn(UnsubscribeResult{}, nil)
	})
	if err != nil {
		fn(UnsubscribeResult{}, err)
	}
}

// callTimeoutGrace is how long a call whose timeout fired still waits for a
// reply that was received but not processed yet.
const callTimeoutGrace = 50 * time.Millisecond

func (c *Client) sendAsync(cmd *protocol.Command, cb func(*protocol.Reply, error)) error {
	return c.sendAsyncOn(nil, cmd, cb)
}

// sendAsyncOn is sendAsync writing to transport t, or to the current transport
// when t is nil.
func (c *Client) sendAsyncOn(t transport, cmd *protocol.Command, cb func(*protocol.Reply, error)) error {
	c.addRequest(cmd.Id, replyResultOf(cmd), cb)

	var err error
	if t != nil {
		err = c.sendOn(t, cmd)
	} else {
		err = c.send(cmd)
	}
	if err != nil {
		// The caller handles the error, so cb must not run as well. A teardown
		// racing with the failed send may have taken the request already and
		// run cb with ErrClientDisconnected: then the caller must not handle it.
		if _, ok := c.popRequest(cmd.Id); !ok {
			return nil
		}
		return err
	}
	go func() {
		c.mu.Lock()
		closeCh := c.closeCh
		c.mu.Unlock()
		select {
		case <-time.After(c.config.ReadTimeout):
			// The reply may have been received already but not processed yet,
			// e.g. when a suspended process resumes and this overdue timer runs
			// before the reader handles the data waiting in the socket. Let that
			// data be processed first, like centrifuge-js does.
			time.Sleep(callTimeoutGrace)
			req, ok := c.popRequest(cmd.Id)
			if !ok {
				return
			}
			req.cb(nil, ErrTimeout)
		case <-closeCh:
			req, ok := c.popRequest(cmd.Id)
			if !ok {
				return
			}
			req.cb(nil, ErrClientDisconnected)
		}
	}()
	return nil
}

func (c *Client) send(cmd *protocol.Command) error {
	c.transportMu.RLock()
	transport := c.transport
	c.transportMu.RUnlock()
	if transport == nil {
		return ErrClientDisconnected
	}
	return c.sendOn(transport, cmd)
}

// setTransportLocked replaces the current transport. Lock must be held outside.
func (c *Client) setTransportLocked(t transport) {
	c.transportMu.Lock()
	c.transport = t
	c.transportMu.Unlock()
}

// sendOn writes cmd to transport t.
func (c *Client) sendOn(t transport, cmd *protocol.Command) error {
	if c.logLevelEnabled(LogLevelTrace) {
		c.traceOutCmd(cmd)
	}
	err := t.Write(cmd, c.config.WriteTimeout)
	if errors.Is(err, errTransportClosed) {
		// The reader handles the reason, which may be to stop.
		return ErrClientDisconnected
	}
	if err != nil {
		go c.handleTransportDisconnect(t, &disconnect{Code: connectingTransportClosed, Reason: "write error", Reconnect: true})
		return ErrClientDisconnected
	}
	return nil
}

// Lock must be held outside.
func (c *Client) isCurrentAttemptLocked(attempt uint64) bool {
	return c.state == StateConnecting && c.connectAttempt == attempt
}

// isConnectedAttemptLocked reports whether the client is still connected by the
// given connect attempt. Lock must be held outside.
func (c *Client) isConnectedAttemptLocked(attempt uint64) bool {
	return c.state == StateConnected && c.connectAttempt == attempt
}

type request struct {
	cb func(*protocol.Reply, error)
	// result is what a reply without an error must carry for cb to handle it.
	result replyResult
}

func (c *Client) addRequest(id uint32, result replyResult, cb func(*protocol.Reply, error)) {
	c.requestsMu.Lock()
	defer c.requestsMu.Unlock()
	c.requests[id] = request{cb: cb, result: result}
}

// replyResult is the result a reply to a command must carry when the command's
// callback reads it.
type replyResult uint8

const (
	replyResultNone replyResult = iota
	replyResultConnect
	replyResultSubscribe
	replyResultRefresh
	replyResultSubRefresh
	replyResultRPC
	replyResultHistory
	replyResultPresence
	replyResultPresenceStats
)

func replyResultOf(cmd *protocol.Command) replyResult {
	switch {
	case cmd.Connect != nil:
		return replyResultConnect
	case cmd.Subscribe != nil:
		return replyResultSubscribe
	case cmd.Refresh != nil:
		return replyResultRefresh
	case cmd.SubRefresh != nil:
		return replyResultSubRefresh
	case cmd.Rpc != nil:
		return replyResultRPC
	case cmd.History != nil:
		return replyResultHistory
	case cmd.Presence != nil:
		return replyResultPresence
	case cmd.PresenceStats != nil:
		return replyResultPresenceStats
	}
	return replyResultNone
}

// malformedReply reports whether a reply without an error lacks what the
// callback of its command reads: the result, or a server-side subscription or
// publication in it. Centrifugo always sends them; only a non-conforming server
// or proxy doesn't.
func malformedReply(result replyResult, r *protocol.Reply) bool {
	switch result {
	case replyResultConnect:
		if r.Connect == nil {
			return true
		}
		for _, sub := range r.Connect.Subs {
			if sub == nil || hasNilPublication(sub.Publications) {
				return true
			}
		}
	case replyResultSubscribe:
		return r.Subscribe == nil || hasNilPublication(r.Subscribe.Publications)
	case replyResultRefresh:
		return r.Refresh == nil
	case replyResultSubRefresh:
		return r.SubRefresh == nil
	case replyResultRPC:
		return r.Rpc == nil
	case replyResultHistory:
		return r.History == nil || hasNilPublication(r.History.Publications)
	case replyResultPresence:
		return r.Presence == nil
	case replyResultPresenceStats:
		return r.PresenceStats == nil
	}
	return false
}

func hasNilPublication(pubs []*protocol.Publication) bool {
	for _, pub := range pubs {
		if pub == nil {
			return true
		}
	}
	return false
}

// popRequest atomically looks up and removes the request with the given id,
// so that only one caller (the actual reply, a timeout, or a close) can ever
// observe it and invoke its callback.
func (c *Client) popRequest(id uint32) (request, bool) {
	c.requestsMu.Lock()
	defer c.requestsMu.Unlock()
	req, ok := c.requests[id]
	if ok {
		delete(c.requests, id)
	}
	return req, ok
}

type disconnect struct {
	Code      uint32
	Reason    string
	Reconnect bool
	// Err is the cause, if known. It's reported when it ends an attempt to
	// connect: the client then stays in connecting, without another event.
	Err error
	// BadData is set, with Err, for data that isn't the protocol: Err is then
	// reported on an established connection too.
	BadData bool
}

// badData is the end of a connection that brought data that isn't the protocol. It
// is almost always a proxy or a login page of a network in the way, which goes
// away: reconnect. Skipping the data could lose a message without anyone knowing.
func badData(reason string, err error) *disconnect {
	return &disconnect{Code: connectingTransportClosed, Reason: reason, Reconnect: true, Err: err, BadData: true}
}

type serverSub struct {
	Offset      uint64
	Epoch       string
	Recoverable bool
}
