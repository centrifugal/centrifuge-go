package centrifuge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/centrifugal/protocol"
	"github.com/gorilla/websocket"
)

// connCountingServer accepts WebSocket connections and counts how many were
// opened and how many were then closed by the client. It never replies, which
// is enough here: these tests are about the token step before the connect
// command.
type connCountingServer struct {
	srv    *httptest.Server
	opened atomic.Int64
	closed atomic.Int64

	mu    sync.Mutex
	conns []*websocket.Conn
}

func newConnCountingServer(t *testing.T) *connCountingServer {
	t.Helper()
	s := &connCountingServer{}
	upgrader := websocket.Upgrader{Subprotocols: []string{"centrifuge-protobuf"}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.opened.Add(1)
		s.mu.Lock()
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				s.closed.Add(1)
				return
			}
		}
	}))
	t.Cleanup(func() {
		s.mu.Lock()
		for _, conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
		s.srv.Close()
	})
	return s
}

func (s *connCountingServer) URL() string {
	return "ws" + strings.TrimPrefix(s.srv.URL, "http") + "/connection/websocket"
}

func waitCondition(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", label)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Regression tests for the token step of Client.startReconnecting. The token is
// requested before the transport is dialed: no connection is open while
// GetToken runs, and an attempt that ends at the token step opens none.
// Centrifugo closes a connection that sends no connect command for a while
// (ClientStaleCloseDelay), so with the dial first a slow GetToken could fail
// every attempt, and an attempt abandoned meanwhile kept its connection open.

// assertNoConnsOpen checks that every connection the client opened, if any, was
// closed again.
func (s *connCountingServer) assertNoConnsOpen(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		opened, closed := s.opened.Load(), s.closed.Load()
		if opened == closed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("client leaked transports: opened %d connections, closed %d", opened, closed)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReconnectDialsNothingOnGetTokenError(t *testing.T) {
	server := newConnCountingServer(t)
	var calls atomic.Int32
	client := NewProtobufClient(server.URL(), Config{
		GetToken: func(ConnectionTokenEvent) (string, error) {
			calls.Add(1)
			return "", errors.New("token service unavailable")
		},
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	_ = client.Connect()
	// Several attempts, each failing to get a token.
	waitCondition(t, "several reconnect attempts", func() bool { return calls.Load() >= 3 })
	client.Close()
	if opened := server.opened.Load(); opened != 0 {
		t.Fatalf("%d connections opened for attempts that got no token", opened)
	}
}

func TestReconnectDialsNothingOnGetTokenUnauthorized(t *testing.T) {
	server := newConnCountingServer(t)
	client := NewProtobufClient(server.URL(), Config{
		GetToken: func(ConnectionTokenEvent) (string, error) {
			return "", ErrUnauthorized
		},
	})
	t.Cleanup(client.Close)
	_ = client.Connect()
	if state := client.State(); state != StateDisconnected {
		t.Fatalf("expected disconnected state after unauthorized, got %s", state)
	}
	if opened := server.opened.Load(); opened != 0 {
		t.Fatalf("%d connections opened for an unauthorized attempt", opened)
	}
}

func TestNoConnectionOpenWhileGetTokenRuns(t *testing.T) {
	server := newConnCountingServer(t)
	getTokenCalled := make(chan struct{}, 1)
	releaseToken := make(chan struct{})
	client := NewProtobufClient(server.URL(), Config{
		GetToken: func(ConnectionTokenEvent) (string, error) {
			getTokenCalled <- struct{}{}
			<-releaseToken
			return "token", nil
		},
	})
	t.Cleanup(client.Close)

	connectDone := make(chan error, 1)
	go func() { connectDone <- client.Connect() }()

	waitCh(t, getTokenCalled, "GetToken call")
	time.Sleep(50 * time.Millisecond)
	if opened := server.opened.Load(); opened != 0 {
		t.Fatalf("%d connections open while GetToken runs", opened)
	}
	// The application disconnects (e.g. to switch users) while the token is
	// requested: the abandoned attempt leaves no connection behind.
	if err := client.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	close(releaseToken)
	_ = waitCh(t, connectDone, "Connect to return")
	time.Sleep(50 * time.Millisecond)
	if opened := server.opened.Load(); opened != 0 {
		t.Fatalf("%d connections opened for an attempt abandoned during GetToken", opened)
	}
	server.assertNoConnsOpen(t)
}

func TestNoCommandBeforeConnectOnNewTransport(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	// Registering the connect request waits while the test holds requestsMu:
	// the client stops right before writing the connect frame.
	client.requestsMu.Lock()
	go func() { _ = client.Connect() }()
	waitCondition(t, "the client to dial", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.current != nil
	})
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		client.transportMu.RLock()
		visible := client.transport != nil
		client.transportMu.RUnlock()
		if visible {
			break
		}
	}
	// A command sent meanwhile without waiting for the connected state, as a
	// subscription's resubscribe timer or GetToken goroutine does, must not use
	// the new transport yet: a server closes a connection whose first frame
	// isn't connect (3501).
	_ = client.send(&protocol.Command{Id: client.nextCmdID(), Subscribe: &protocol.SubscribeRequest{Channel: "news"}})
	client.requestsMu.Unlock()

	waitCh(t, connected, "connected")
	received := s.Received()
	if len(received) == 0 {
		t.Fatal("no commands received")
	}
	if received[0].Connect == nil {
		t.Fatalf("the first command on the connection must be connect, got %v", received[0])
	}
}

func TestSubscriptionDoesNotSubscribeWhileClientConnects(t *testing.T) {
	s := NewFakeServer(t)
	var connects atomic.Int32
	connectReceived := make(chan struct{}, 1)
	releaseConnect := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseConnect) }) }
	t.Cleanup(release)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && connects.Add(1) == 2 {
			connectReceived <- struct{}{}
			<-releaseConnect
		}
		return nil
	}
	client := connectFakeClient(t, s, Config{MinReconnectDelay: 10 * time.Millisecond, MaxReconnectDelay: 20 * time.Millisecond})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan struct{}, 1)
	sub.OnSubscribed(func(SubscribedEvent) {
		select {
		case subscribed <- struct{}{}:
		default:
		}
	})
	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed")

	// Reconnect, and keep the connect reply pending once the connect frame is sent.
	s.CloseConnection()
	waitCh(t, connectReceived, "reconnect")
	waitCondition(t, "the new transport", func() bool {
		client.transportMu.RLock()
		defer client.transportMu.RUnlock()
		return client.transport != nil
	})
	// A resubscribe timer fires meanwhile (as after a subscribe error), then
	// the application unsubscribes.
	sub.resubscribe()
	if err := sub.Unsubscribe(); err != nil {
		t.Fatal(err)
	}
	release()

	// A subscribe of another channel after the connect: its reply means the
	// server has processed everything the client sent before.
	marker, err := client.NewSubscription("marker")
	if err != nil {
		t.Fatal(err)
	}
	markerSubscribed := make(chan struct{}, 1)
	marker.OnSubscribed(func(SubscribedEvent) {
		select {
		case markerSubscribed <- struct{}{}:
		default:
		}
	})
	waitCondition(t, "connected", func() bool { return client.State() == StateConnected })
	_ = marker.Subscribe()
	waitCh(t, markerSubscribed, "marker subscribed")

	var subscribes, unsubscribes, connectsSeen int
	for _, cmd := range s.Received() {
		switch {
		case cmd.Connect != nil:
			connectsSeen++
		case connectsSeen == 2 && cmd.Subscribe != nil && cmd.Subscribe.Channel == "news":
			subscribes++
		case connectsSeen == 2 && cmd.Unsubscribe != nil && cmd.Unsubscribe.Channel == "news":
			unsubscribes++
		}
	}
	if subscribes != unsubscribes {
		t.Fatalf("the server keeps a subscription the client unsubscribed: %d subscribe(s) and %d unsubscribe(s) after the reconnect", subscribes, unsubscribes)
	}
}

func TestStaleConnectErrorDoesNotDisconnectNewerConnection(t *testing.T) {
	s := NewFakeServer(t)
	var connects atomic.Int32
	connectReceived := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseReply := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseReply)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && connects.Add(1) == 1 {
			connectReceived <- struct{}{}
			<-release
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 101, Message: "unauthorized"}}
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	_ = client.Connect()
	waitCh(t, connectReceived, "first connect")
	waitCondition(t, "the first transport", func() bool {
		client.transportMu.RLock()
		defer client.transportMu.RUnlock()
		return client.transport != nil
	})
	client.transportMu.RLock()
	first := client.transport.(*websocketTransport)
	client.transportMu.RUnlock()

	// Closing the first transport, which the handling of its permanent connect
	// error does after its attempt check, now waits for the test, as a close
	// frame write on a stalled network does.
	first.mu.Lock()
	releaseReply()
	waitCondition(t, "the connect error to be handled", func() bool {
		client.transportMu.RLock()
		defer client.transportMu.RUnlock()
		return client.transport == nil
	})
	// Meanwhile the application reconnects.
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	waitCh(t, connected, "the newer connection")
	first.mu.Unlock()

	time.Sleep(200 * time.Millisecond)
	if state := client.State(); state != StateConnected {
		t.Fatalf("the error of an abandoned connect attempt ended the newer connection: state %s", state)
	}
}

func TestSetTokenAfterExpiredTokenWithoutGetTokenConnects(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && cmd.Connect.Token == "expired" {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 109, Message: "token expired"}}
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{
		Token:             "expired",
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	disconnected := make(chan DisconnectedEvent, 4)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	// Without GetToken the expired token can't be refreshed: the client ends
	// disconnected as unauthorized.
	_ = client.Connect()
	if e := waitCh(t, disconnected, "disconnected"); e.Code != disconnectedUnauthorized {
		t.Fatalf("expected an unauthorized disconnect, got %d %s", e.Code, e.Reason)
	}

	// The application sets a fresh token and connects again.
	client.SetToken("fresh")
	_ = client.Connect()
	select {
	case <-connected:
	case e := <-disconnected:
		t.Fatalf("disconnected (%d %s) instead of connecting with the token set by SetToken", e.Code, e.Reason)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting to connect with the token set by SetToken")
	}
	received := s.Received()
	for i := len(received) - 1; i >= 0; i-- {
		if received[i].Connect != nil {
			if token := received[i].Connect.Token; token != "fresh" {
				t.Fatalf("expected the connect to use the token set by SetToken, got %q", token)
			}
			break
		}
	}
}

func TestSetTokenKeepsRefreshRequiredWithGetToken(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{
		GetToken: func(ConnectionTokenEvent) (string, error) { return "from-get-token", nil },
	})
	closeOnCleanup(t, client)
	client.mu.Lock()
	client.refreshRequired = true
	client.mu.Unlock()

	// With GetToken the token set meanwhile may be the expired one: the next
	// connect still asks GetToken for a fresh token.
	client.SetToken("maybe-stale")
	client.mu.Lock()
	required := client.refreshRequired
	client.mu.Unlock()
	if !required {
		t.Fatal("SetToken must not clear the pending token refresh when GetToken is set")
	}
}

// A token from GetToken is used until the server refuses it: attempts that fail
// before the server saw it don't ask for another one.
func TestTokenKeptWhenAttemptsFailAfterRefusedToken(t *testing.T) {
	for _, how := range []string{"token expired error", "state invalidated"} {
		t.Run(how, func(t *testing.T) {
			s := NewFakeServer(t)
			s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
				if cmd.Connect != nil && cmd.Connect.Token == "expired" {
					return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 109, Message: "token expired"}}
				}
				return nil
			}
			var refuse atomic.Int32 // Dials to refuse.
			var calls atomic.Int32
			config := Config{
				Token:             "old",
				MinReconnectDelay: 10 * time.Millisecond,
				MaxReconnectDelay: 10 * time.Millisecond,
				NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if refuse.Add(-1) >= 0 {
						return nil, errors.New("no network")
					}
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				},
				GetToken: func(ConnectionTokenEvent) (string, error) {
					return fmt.Sprintf("new %d", calls.Add(1)), nil
				},
			}
			if how == "token expired error" {
				config.Token = "expired"
			}
			client := NewProtobufClient(s.URL(), config)
			t.Cleanup(client.Close)
			connected := make(chan struct{}, 2)
			client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
			client.OnError(func(e ErrorEvent) {
				var connectError ConnectError
				if errors.As(e.Error, &connectError) {
					refuse.Store(3)
				}
			})
			_ = client.Connect()
			waitCh(t, connected, "connected")
			if how == "state invalidated" {
				refuse.Store(3)
				s.SendPush(&protocol.Push{Disconnect: &protocol.Disconnect{Code: 3014, Reason: "state invalidated"}})
				waitCh(t, connected, "connected again")
			}
			if left := refuse.Load(); left >= 0 {
				t.Fatalf("%d dials were not refused yet, the test shows nothing", left)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("GetToken was called %d times, expected once", n)
			}
			received := s.Received()
			for i := len(received) - 1; i >= 0; i-- {
				if received[i].Connect != nil {
					if token := received[i].Connect.Token; token != "new 1" {
						t.Fatalf("connected with the token %q, expected the one GetToken returned", token)
					}
					break
				}
			}
		})
	}
}

// A token from GetToken that the server refuses as invalid isn't used again.
func TestInvalidTokenIsReplacedByNextConnect(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && cmd.Connect.Token == "new 1" {
			s.mu.Lock()
			defer s.mu.Unlock()
			_ = s.current.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(3500, "invalid token"), time.Now().Add(time.Second))
		}
		return nil
	}
	var calls atomic.Int32
	client := NewProtobufClient(s.URL(), Config{
		GetToken: func(ConnectionTokenEvent) (string, error) {
			return fmt.Sprintf("new %d", calls.Add(1)), nil
		},
	})
	t.Cleanup(client.Close)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
	disconnected := make(chan DisconnectedEvent, 4)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	_ = client.Connect()
	if e := waitCh(t, disconnected, "disconnected"); e.Code != 3500 {
		t.Fatalf("disconnected with %d, expected 3500", e.Code)
	}
	_ = client.Connect()
	select {
	case <-connected:
	case e := <-disconnected:
		t.Fatalf("disconnected with %d %s: the refused token was sent again", e.Code, e.Reason)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting to connect")
	}
}

// The expired token isn't sent again, also when the handler of its error disconnects.
func TestExpiredTokenIsReplacedAfterDisconnectInOnError(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && cmd.Connect.Token == "expired" {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 109, Message: "token expired"}}
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{
		Token:    "expired",
		GetToken: func(ConnectionTokenEvent) (string, error) { return "new", nil },
	})
	t.Cleanup(client.Close)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
	disconnected := make(chan struct{}, 4)
	client.OnDisconnected(func(DisconnectedEvent) { disconnected <- struct{}{} })
	client.OnError(func(ErrorEvent) { _ = client.Disconnect() })
	_ = client.Connect()
	waitCh(t, disconnected, "disconnected")
	_ = client.Connect()
	select {
	case <-connected:
	case <-disconnected:
		t.Fatal("the expired token was sent again")
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting to connect")
	}
}

func TestSetTokenFromOnErrorOfExpiredTokenConnects(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && cmd.Connect.Token == "expired" {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 109, Message: "token expired"}}
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{
		Token:             "expired",
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	// The application replaces the expired token as soon as it's reported.
	client.OnError(func(e ErrorEvent) {
		if _, ok := e.Error.(ConnectError); ok {
			client.SetToken("fresh")
		}
	})
	disconnected := make(chan DisconnectedEvent, 4)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	_ = client.Connect()
	select {
	case <-connected:
	case e := <-disconnected:
		t.Fatalf("disconnected (%d %s) instead of connecting with the token set in OnError", e.Code, e.Reason)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting to connect with the token set in OnError")
	}
	received := s.Received()
	for i := len(received) - 1; i >= 0; i-- {
		if received[i].Connect != nil {
			if token := received[i].Connect.Token; token != "fresh" {
				t.Fatalf("expected the connect to use the token set in OnError, got %q", token)
			}
			break
		}
	}
}

// Centrifugo closes a connection that sends no connect command within its stale
// close delay. With the dial before GetToken, a GetToken slower than that let the
// server close the connection before its connect command: the attempt failed
// and the client connected only with the next one.
func TestSlowGetTokenConnectsWithTheFirstConnection(t *testing.T) {
	s := NewFakeServer(t)
	s.StaleCloseDelay = 100 * time.Millisecond
	var dials atomic.Int64
	client := NewProtobufClient(s.URL(), Config{
		NetDialContext: countDials(&dials),
		GetToken: func(ConnectionTokenEvent) (string, error) {
			time.Sleep(300 * time.Millisecond)
			return "token", nil
		},
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})
	_ = client.Connect()
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatalf("not connected with a GetToken slower than the server's stale close delay (state %s)", client.State())
	}
	if n := dials.Load(); n != 1 {
		t.Fatalf("%d connections dialed: the first one was closed by the server while GetToken ran", n)
	}
}

// The token is read for the connect command after the dial: a token set with
// SetToken while the dial is in progress is the one the connect carries.
func TestSetTokenDuringDialIsUsedForConnect(t *testing.T) {
	s := NewFakeServer(t)
	dialStarted := make(chan struct{}, 1)
	releaseDial := make(chan struct{})
	var dials atomic.Int32
	client := NewProtobufClient(s.URL(), Config{
		Token:            "old",
		HandshakeTimeout: 5 * time.Second,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				dialStarted <- struct{}{}
				<-releaseDial
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	})
	closeOnCleanup(t, client)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	go func() { _ = client.Connect() }()
	waitCh(t, dialStarted, "dial")
	client.SetToken("fresh")
	close(releaseDial)
	waitCh(t, connected, "connected")

	for _, cmd := range s.Received() {
		if cmd.Connect != nil {
			if cmd.Connect.Token != "fresh" {
				t.Fatalf("expected the connect to carry the token set during the dial, got %q", cmd.Connect.Token)
			}
			return
		}
	}
	t.Fatal("no connect command received")
}

// Without GetToken, a reconnect with an expired token reports a configuration
// error. SetToken from its OnError handler must let that attempt connect with
// the token set instead of disconnecting as unauthorized.
func TestSetTokenFromOnErrorOfConfigurationErrorConnects(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && cmd.Connect.Token == "expired" {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 109, Message: "token expired"}}
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{
		Token:             "expired",
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	client.OnError(func(e ErrorEvent) {
		if _, ok := e.Error.(ConfigurationError); ok {
			client.SetToken("fresh")
		}
	})
	disconnected := make(chan DisconnectedEvent, 4)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	_ = client.Connect()
	select {
	case <-connected:
	case e := <-disconnected:
		t.Fatalf("disconnected (%d %s) instead of connecting with the token set in OnError", e.Code, e.Reason)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting to connect with the token set in OnError")
	}
	received := s.Received()
	for i := len(received) - 1; i >= 0; i-- {
		if received[i].Connect != nil {
			if token := received[i].Connect.Token; token != "fresh" {
				t.Fatalf("expected the connect to use the token set in OnError, got %q", token)
			}
			break
		}
	}
}

// A disconnect teardown moved subscriptions to subscribing after releasing the
// client lock. A connect completing in between skipped the subscriptions still
// subscribed, and the teardown then left them subscribing with nothing to
// resubscribe them. The teardown is one lock hold now; the test connects while
// its events still wait: a subscribing handler blocks the callback goroutine.
func TestConnectDuringDisconnectTeardownResubscribesAllSubscriptions(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	const numSubs = 5
	subs := make([]*Subscription, 0, numSubs)
	var block atomic.Bool
	release := make(chan struct{})
	for i := 0; i < numSubs; i++ {
		sub, err := client.NewSubscription(fmt.Sprintf("ch%d", i))
		if err != nil {
			t.Fatal(err)
		}
		sub.OnSubscribing(func(SubscribingEvent) {
			if block.Load() {
				<-release
			}
		})
		_ = sub.Subscribe()
		subs = append(subs, sub)
	}
	countSubs := func(state SubState) int {
		n := 0
		for _, sub := range subs {
			if sub.State() == state {
				n++
			}
		}
		return n
	}
	_ = client.Connect()
	waitCondition(t, "subscribed", func() bool {
		return client.State() == StateConnected && countSubs(SubStateSubscribed) == numSubs
	})

	block.Store(true)
	released := false
	releaseQueue := func() {
		if !released {
			released = true
			block.Store(false)
			close(release)
		}
	}
	defer releaseQueue()

	disconnectDone := make(chan struct{})
	go func() {
		defer close(disconnectDone)
		_ = client.Disconnect()
	}()
	waitCondition(t, "the teardown to queue a subscribing event", func() bool {
		return client.State() == StateDisconnected && countSubs(SubStateSubscribing) > 0
	})
	go func() { _ = client.Connect() }()
	waitCondition(t, "connect during the teardown", func() bool {
		return client.State() == StateConnected && countSubs(SubStateSubscribed) == numSubs
	})
	releaseQueue()
	waitCh(t, disconnectDone, "disconnect")
	time.Sleep(300 * time.Millisecond)

	if n := countSubs(SubStateSubscribed); n != numSubs {
		t.Fatalf("%d of %d subscriptions subscribed after a connect during the disconnect teardown", n, numSubs)
	}
}

// countDials returns a NetDialContext counting the dials it makes.
func countDials(dials *atomic.Int64) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
}

// A reconnect teardown waits for its handlers before scheduling a reconnect. A
// Disconnect() and a Connect() while they run start a newer attempt, which the
// teardown's reconnect must not replace with another dial.
func TestReconnectTeardownDoesNotReplaceConnectCalledMeanwhile(t *testing.T) {
	s := NewFakeServer(t)
	var connects atomic.Int32
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		// Longer than the reconnect delay, so a reconnect scheduled by the
		// teardown fires while the application's connect is pending.
		if cmd.Connect != nil && connects.Add(1) > 1 {
			time.Sleep(400 * time.Millisecond)
		}
		return nil
	}
	var dials atomic.Int64
	client := NewProtobufClient(s.URL(), Config{
		NetDialContext:    countDials(&dials),
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	inHandler := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	client.OnConnecting(func(e ConnectingEvent) {
		if e.Code == connectingTransportClosed {
			once.Do(func() {
				inHandler <- struct{}{}
				<-release
			})
		}
	})

	_ = client.Connect()
	waitCondition(t, "connected", func() bool { return client.State() == StateConnected })
	s.CloseConnection()
	waitCh(t, inHandler, "connecting handler of the reconnect teardown")
	_ = client.Disconnect()
	go func() { _ = client.Connect() }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	waitCondition(t, "connected again", func() bool { return client.State() == StateConnected })
	time.Sleep(time.Second)

	if n := dials.Load(); n != 2 {
		t.Fatalf("expected 2 dials (the initial and the application's Connect), got %d", n)
	}
}

// Connect() waits for its connecting handler before starting its attempt. A
// Disconnect() and a second Connect() meanwhile start a newer attempt, which the
// first Connect() must not replace.
func TestConnectDoesNotReplaceConnectCalledDuringItsHandler(t *testing.T) {
	s := NewFakeServer(t)
	var dials atomic.Int64
	client := NewProtobufClient(s.URL(), Config{
		NetDialContext:    countDials(&dials),
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	inHandler := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	client.OnConnecting(func(ConnectingEvent) {
		once.Do(func() {
			inHandler <- struct{}{}
			<-release
		})
	})

	go func() { _ = client.Connect() }()
	waitCh(t, inHandler, "connecting handler")
	_ = client.Disconnect()
	go func() { _ = client.Connect() }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	waitCondition(t, "connected", func() bool { return client.State() == StateConnected })
	time.Sleep(500 * time.Millisecond)

	if n := dials.Load(); n != 1 {
		t.Fatalf("expected 1 dial, got %d", n)
	}
}

// assertSubscribedAfterNewConnection waits for the subscribe on the new
// connection to succeed and fails with the subscription's state otherwise.
func assertSubscribedAfterNewConnection(t *testing.T, sub *Subscription) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for sub.State() != SubStateSubscribed && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if state := sub.State(); state != SubStateSubscribed {
		t.Fatalf("expected subscribed after the new connection's subscribe succeeded, got %s: the subscribe error of the ended connection unsubscribed it", state)
	}
}

// A subscribe error is reported through OnError, which waits for the handler,
// before the subscription unsubscribes. If the connection the subscribe was
// sent on ended meanwhile and a new connection resubscribed, the old error
// unsubscribed the subscription while the server kept the new subscribe.
func TestSubscribeErrorOfEndedConnectionDoesNotUnsubscribe(t *testing.T) {
	s := NewFakeServer(t)
	var subscribes atomic.Int32
	releaseSecondReply := make(chan struct{})
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Subscribe == nil {
			return nil
		}
		if subscribes.Add(1) == 1 {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 106, Message: "limit exceeded"}}
		}
		// The new connection's subscribe succeeds, once the old error is handled.
		<-releaseSecondReply
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	sub, err := client.NewSubscription("ch")
	if err != nil {
		t.Fatal(err)
	}
	inHandler := make(chan struct{}, 1)
	releaseHandler := make(chan struct{})
	var once sync.Once
	sub.OnError(func(e SubscriptionErrorEvent) {
		var subscribeErr SubscriptionSubscribeError
		if errors.As(e.Error, &subscribeErr) {
			once.Do(func() {
				inHandler <- struct{}{}
				<-releaseHandler
			})
		}
	})

	_ = client.Connect()
	waitCondition(t, "connected", func() bool { return client.State() == StateConnected })
	_ = sub.Subscribe()
	waitCh(t, inHandler, "OnError of the first subscribe")
	_ = client.Disconnect()
	_ = client.Connect()
	waitCondition(t, "subscribe on the new connection", func() bool { return subscribes.Load() == 2 })
	close(releaseHandler)
	time.Sleep(200 * time.Millisecond)
	close(releaseSecondReply)
	assertSubscribedAfterNewConnection(t, sub)
}

// The same without an application call: a slow OnError handler stalls the
// reader, and the client's ping timeout replaces the connection.
func TestSubscribeErrorOfConnectionEndedByPingTimeoutDoesNotUnsubscribe(t *testing.T) {
	s := NewFakeServer(t)
	var connects, subscribes atomic.Int32
	releaseSecondReply := make(chan struct{})
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		switch {
		case cmd.Connect != nil:
			if connects.Add(1) == 1 {
				// The fake server doesn't ping: this connection ends by ping timeout.
				return &protocol.Reply{Id: cmd.Id, Connect: &protocol.ConnectResult{Client: "c1", Ping: 1}}
			}
		case cmd.Subscribe != nil:
			if subscribes.Add(1) == 1 {
				return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 106, Message: "limit exceeded"}}
			}
			<-releaseSecondReply
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{
		MaxServerPingDelay: 100 * time.Millisecond,
		MinReconnectDelay:  10 * time.Millisecond,
		MaxReconnectDelay:  20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	sub, err := client.NewSubscription("ch")
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	sub.OnError(func(e SubscriptionErrorEvent) {
		var subscribeErr SubscriptionSubscribeError
		if errors.As(e.Error, &subscribeErr) {
			once.Do(func() {
				// Returns once the new connection resubscribed.
				deadline := time.Now().Add(5 * time.Second)
				for subscribes.Load() < 2 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
			})
		}
	})

	_ = client.Connect()
	_ = sub.Subscribe()
	waitCondition(t, "subscribe on a new connection", func() bool { return subscribes.Load() == 2 })
	time.Sleep(200 * time.Millisecond)
	close(releaseSecondReply)
	assertSubscribedAfterNewConnection(t, sub)
}

func TestResubscribeWhileDisconnectedDoesNotFetchToken(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{})
	closeOnCleanup(t, client)
	var calls atomic.Int32
	sub, err := client.NewSubscription("news", SubscriptionConfig{
		GetToken: func(SubscriptionTokenEvent) (string, error) {
			calls.Add(1)
			return "token", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The client isn't connected: the subscription waits in subscribing.
	_ = sub.Subscribe()
	// A resubscribe timer fires meanwhile.
	sub.resubscribe()
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("GetToken called %d time(s) for a subscribe that can't be sent while the client is disconnected", n)
	}
	if sub.inflight.Load() {
		t.Fatal("the subscription is left in flight")
	}
}

// Subscription tokens fetched when subscriptions resubscribe on connect. That
// resubscribe runs while the connect reply callback holds the client mutex, so
// GetToken must not run there: a failure is reported through event handlers,
// which take the mutex, and a slow GetToken or one calling client methods would
// block the whole client.

// stateReturnsWithin reports whether client.State() returns within d.
func stateReturnsWithin(client *Client, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		client.State()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// closeOnCleanup closes the client when the test ends without waiting more
// than a second, so a client deadlocked by the bug under test fails the test's
// assertion instead of hanging it.
func closeOnCleanup(t *testing.T, client *Client) {
	t.Cleanup(func() {
		closed := make(chan struct{})
		go func() {
			client.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(time.Second):
		}
	})
}

// subscribeBeforeConnect registers the subscriptions before connecting, so
// their tokens are fetched by the resubscribe on connect, and waits until the
// client is connected.
func subscribeBeforeConnect(t *testing.T, client *Client, subs ...*Subscription) {
	t.Helper()
	connectedCh := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })
	for _, sub := range subs {
		_ = sub.Subscribe()
	}
	_ = client.Connect()
	waitCh(t, connectedCh, "connected")
	// Let the connect reply callback reach the resubscribe.
	time.Sleep(50 * time.Millisecond)
}

func TestSubscriptionGetTokenFailureOnConnectDoesNotBlockClient(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		unsubscribed bool
	}{
		{name: "error", err: errors.New("token service unavailable")},
		{name: "unauthorized", err: ErrUnauthorized, unsubscribed: true},
		{name: "empty token", unsubscribed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewFakeServer(t)
			client := NewProtobufClient(s.URL(), Config{})
			closeOnCleanup(t, client)
			sub, err := client.NewSubscription("private", SubscriptionConfig{
				GetToken: func(SubscriptionTokenEvent) (string, error) {
					return "", tc.err
				},
				MinResubscribeDelay: time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			errCh := make(chan SubscriptionErrorEvent, 16)
			sub.OnError(func(e SubscriptionErrorEvent) {
				select {
				case errCh <- e:
				default:
				}
			})
			unsubscribedCh := make(chan UnsubscribedEvent, 1)
			sub.OnUnsubscribed(func(e UnsubscribedEvent) { unsubscribedCh <- e })

			subscribeBeforeConnect(t, client, sub)
			if !stateReturnsWithin(client, time.Second) {
				t.Fatal("client.State() blocked after a subscription token failure on connect")
			}
			if tc.unsubscribed {
				if e := waitCh(t, unsubscribedCh, "unsubscribed"); e.Code != unsubscribedUnauthorized {
					t.Fatalf("expected unauthorized unsubscribe, got %d", e.Code)
				}
			} else {
				waitCh(t, errCh, "subscription error")
			}
			disconnected := make(chan error, 1)
			go func() { disconnected <- client.Disconnect() }()
			if err := waitCh(t, disconnected, "Disconnect to return"); err != nil {
				t.Fatalf("disconnect: %v", err)
			}
		})
	}
}

func TestSubscriptionGetTokenCanCallClientOnConnect(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	sub, err := client.NewSubscription("private", SubscriptionConfig{
		GetToken: func(SubscriptionTokenEvent) (string, error) {
			return fmt.Sprintf("token-%s", client.State()), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	subscribedCh := make(chan SubscribedEvent, 1)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribedCh <- e })

	subscribeBeforeConnect(t, client, sub)
	if !stateReturnsWithin(client, time.Second) {
		t.Fatal("client blocked by a subscription GetToken calling client.State() on connect")
	}
	waitCh(t, subscribedCh, "subscribed")
	if token := s.LastSubscribe().Token; token != "token-connected" {
		t.Fatalf("unexpected subscribe token %q", token)
	}
}

func TestSlowSubscriptionTokensOnConnectDoNotBlockClient(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	const numSubs = 5
	subscribedCh := make(chan struct{}, numSubs)
	subs := make([]*Subscription, 0, numSubs)
	for i := 0; i < numSubs; i++ {
		sub, err := client.NewSubscription(fmt.Sprintf("private%d", i), SubscriptionConfig{
			GetToken: func(SubscriptionTokenEvent) (string, error) {
				time.Sleep(300 * time.Millisecond)
				return "token", nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		sub.OnSubscribed(func(SubscribedEvent) { subscribedCh <- struct{}{} })
		subs = append(subs, sub)
	}

	subscribeBeforeConnect(t, client, subs...)
	started := time.Now()
	client.State()
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("client.State() blocked for %s while subscription tokens were fetched", elapsed)
	}
	for i := 0; i < numSubs; i++ {
		waitCh(t, subscribedCh, "subscribed")
	}
}

// Connect attempts superseded by Disconnect and a new Connect, and transports
// replaced by a newer connection. Callbacks of the old attempt or transport
// must not act on the client's current connection.

func countConnects(s *FakeServer) int {
	connects := 0
	for _, cmd := range s.Received() {
		if cmd.Connect != nil {
			connects++
		}
	}
	return connects
}

func TestSupersededConnectAttemptKeepsNewToken(t *testing.T) {
	s := NewFakeServer(t)
	firstTokenRequested := make(chan struct{})
	releaseFirstToken := make(chan struct{})
	var tokenCalls atomic.Int32
	client := NewProtobufClient(s.URL(), Config{
		GetToken: func(ConnectionTokenEvent) (string, error) {
			if tokenCalls.Add(1) == 1 {
				close(firstTokenRequested)
				<-releaseFirstToken
				return "A", nil
			}
			return "unexpected", nil
		},
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	connectedCh := make(chan struct{}, 4)
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })

	go func() { _ = client.Connect() }()
	waitCh(t, firstTokenRequested, "first GetToken call")
	// Switch the user while the first attempt waits for its token.
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	client.SetToken("B")
	_ = client.Connect()
	waitCh(t, connectedCh, "connected with token B")
	close(releaseFirstToken)
	time.Sleep(100 * time.Millisecond)

	s.CloseConnection()
	waitCh(t, connectedCh, "reconnected")
	for _, cmd := range s.Received() {
		if cmd.Connect != nil && cmd.Connect.Token != "B" {
			t.Fatalf("connect sent with token %q after SetToken(\"B\")", cmd.Connect.Token)
		}
	}
}

func TestReplacedTransportCloseDoesNotTearDownNewConnection(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	subscribedCh := make(chan struct{}, 4)
	sub.OnSubscribed(func(SubscribedEvent) { subscribedCh <- struct{}{} })
	inHandler := make(chan struct{}, 1)
	releaseHandler := make(chan struct{})
	var once sync.Once
	sub.OnPublication(func(PublicationEvent) {
		once.Do(func() {
			inHandler <- struct{}{}
			<-releaseHandler
		})
	})
	_ = sub.Subscribe()
	_ = client.Connect()
	waitCh(t, subscribedCh, "subscribed")

	// The first connection's reader waits in the publication handler while the
	// application reconnects.
	s.PublishChannel("news", []byte(`{}`))
	waitCh(t, inHandler, "publication handler")
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	_ = client.Connect()
	waitCondition(t, "new connection", func() bool { return client.State() == StateConnected })
	close(releaseHandler)
	time.Sleep(300 * time.Millisecond)

	if state := client.State(); state != StateConnected {
		t.Fatalf("expected connected, got %s", state)
	}
	if connects := countConnects(s); connects != 2 {
		t.Fatalf("expected 2 connect commands, got %d: the first connection's close tore down the second", connects)
	}
}

func TestTransportClosedWhileConnectingRetriesWithoutConnectTimeout(t *testing.T) {
	s := NewFakeServer(t)
	var connects atomic.Int32
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil && connects.Add(1) == 1 {
			// Drop the first connection before its connect reply.
			s.CloseConnection()
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{
		ReadTimeout:       5 * time.Second,
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)
	connectedCh := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })

	started := time.Now()
	_ = client.Connect()
	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("not connected %s after the connection closed while connecting: the client waits for the connect reply timeout (%s)", time.Since(started), client.config.ReadTimeout)
	}
}

// Events used to be queued after the lock of their state change was released. A
// subscribing handler calling Disconnect() and Connect() during a reconnect
// teardown then got its events queued first: the application saw disconnected
// and connecting before the teardown's connecting, and connecting twice in a
// row. The teardown waits for the server-side subscribing handler, which makes
// that deterministic: the restarting handler runs while the teardown waits.
func TestEventsFollowStateOrderWhenHandlerRestartsDuringTeardown(t *testing.T) {
	s := NewFakeServer(t)
	s.ConnectResult.Subs = map[string]*protocol.SubscribeResult{"server": {}}
	client := NewProtobufClient(s.URL(), Config{
		MinReconnectDelay: 10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	closeOnCleanup(t, client)

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	client.OnConnecting(func(e ConnectingEvent) { record(fmt.Sprintf("connecting %d", e.Code)) })
	client.OnConnected(func(ConnectedEvent) { record("connected") })
	client.OnDisconnected(func(e DisconnectedEvent) { record(fmt.Sprintf("disconnected %d", e.Code)) })
	client.OnSubscribing(func(ServerSubscribingEvent) {})

	sub, err := client.NewSubscription("ch")
	if err != nil {
		t.Fatal(err)
	}
	var restarted atomic.Bool
	sub.OnSubscribing(func(e SubscribingEvent) {
		if e.Code == subscribingTransportClosed && restarted.CompareAndSwap(false, true) {
			_ = client.Disconnect()
			_ = client.Connect()
		}
	})
	subscribed := make(chan struct{}, 4)
	sub.OnSubscribed(func(SubscribedEvent) { subscribed <- struct{}{} })
	_ = sub.Subscribe()
	_ = client.Connect()
	waitCh(t, subscribed, "subscribed")

	mu.Lock()
	events = nil
	mu.Unlock()
	s.CloseConnection()
	waitCh(t, subscribed, "subscribed again after the restart from the handler")
	waitCondition(t, "connected", func() bool { return client.State() == StateConnected })
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		fmt.Sprintf("connecting %d", connectingTransportClosed),
		fmt.Sprintf("disconnected %d", disconnectedDisconnectCalled),
		fmt.Sprintf("connecting %d", connectingConnectCalled),
		"connected",
	}
	if strings.Join(events, ", ") != strings.Join(want, ", ") {
		t.Fatalf("events %v, want %v", events, want)
	}
}

func TestStaleUnsubscribeErrorDoesNotDisconnectNewerConnection(t *testing.T) {
	s := NewFakeServer(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Unsubscribe != nil {
			<-release // Leave the unsubscribe without a reply.
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	connected := make(chan struct{}, 2)
	client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
	connecting := make(chan ConnectingEvent, 4)
	client.OnConnecting(func(e ConnectingEvent) { connecting <- e })
	sub, err := client.NewSubscription("test")
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan struct{}, 1)
	sub.OnSubscribed(func(SubscribedEvent) { subscribed <- struct{}{} })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, connected, "connected")
	waitCh(t, connecting, "connecting")
	waitCh(t, subscribed, "subscribed")
	_ = sub.Unsubscribe()

	// Disconnect fails the pending unsubscribe in a new goroutine. Here that
	// goroutine runs only after the client is connected again.
	proceed, handled := make(chan struct{}), make(chan struct{})
	client.requestsMu.Lock()
	if len(client.requests) != 1 {
		client.requestsMu.Unlock()
		t.Fatal("the unsubscribe is not pending")
	}
	for id, req := range client.requests {
		cb := req.cb
		req.cb = func(reply *protocol.Reply, err error) {
			<-proceed
			cb(reply, err)
			close(handled)
		}
		client.requests[id] = req
	}
	client.requestsMu.Unlock()
	_ = client.Disconnect()
	_ = client.Connect()
	waitCh(t, connected, "connected again")
	waitCh(t, connecting, "connecting again")
	close(proceed)
	waitCh(t, handled, "the unsubscribe error to be handled")

	select {
	case e := <-connecting:
		t.Fatalf("the unsubscribe of the old connection ended the new one: %d %s", e.Code, e.Reason)
	case <-time.After(100 * time.Millisecond):
	}
}
