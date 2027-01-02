package centrifuge

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// fakeStreamServer speaks the protocol over HTTP streaming, in both formats, and
// over WebSocket, in Protobuf. The hooks replace a whole answer: they return true
// if they gave one.
type fakeStreamServer struct {
	*httptest.Server
	onStream    func(w http.ResponseWriter, r *http.Request) bool
	onEmulation func(w http.ResponseWriter, r *http.Request, cmds []*protocol.Command) bool
	onWebsocket func(w http.ResponseWriter, r *http.Request) bool
	ping        uint32

	mu        sync.Mutex
	out       chan []byte // to the current stream
	end       chan struct{}
	tried     []string // what the client tried to connect with, in order
	triedAt   []time.Time
	emulation [][]*protocol.Command
	largest   int
}

func encodeReplies(json bool, replies ...*protocol.Reply) []byte {
	var out []byte
	for _, r := range replies {
		if json {
			data, err := protocol.NewJSONReplyEncoder().Encode(r)
			if err != nil {
				panic(err)
			}
			out = append(append(out, data...), '\n')
			continue
		}
		data, err := r.MarshalCF()
		if err != nil {
			panic(err)
		}
		out = append(binary.AppendUvarint(out, uint64(len(data))), data...)
	}
	return out
}

func decodeCommands(json bool, data []byte) (cmds []*protocol.Command) {
	var decoder protocol.CommandDecoder = protocol.NewProtobufCommandDecoder(data)
	if json {
		decoder = protocol.NewJSONCommandDecoder(data)
	}
	for {
		cmd, err := decoder.Decode()
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		if err != nil {
			return cmds
		}
	}
}

func isJSON(r *http.Request) bool { return r.Header.Get("Content-Type") == "application/json" }

func newFakeStreamServer(t *testing.T) *fakeStreamServer {
	s := &fakeStreamServer{ping: 25}
	mux := http.NewServeMux()
	mux.HandleFunc("/connection/http_stream", func(w http.ResponseWriter, r *http.Request) {
		s.try("http_stream")
		if s.onStream != nil && s.onStream(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		cmds := decodeCommands(isJSON(r), body)
		if len(cmds) != 1 || cmds[0].Connect == nil {
			t.Errorf("expected a connect command, got %v", cmds)
			return
		}
		out, end := make(chan []byte, 1024), make(chan struct{})
		s.mu.Lock()
		s.out, s.end = out, end
		s.mu.Unlock()
		_, _ = w.Write(encodeReplies(isJSON(r), &protocol.Reply{Id: cmds[0].Id, Connect: &protocol.ConnectResult{
			Client: "c", Ping: s.ping, Session: "session", Node: "node",
		}}))
		for {
			w.(http.Flusher).Flush()
			select {
			case data := <-out:
				_, _ = w.Write(data)
			case <-end:
				return
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("/emulation", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct{ Session, Node, Data string }
		if isJSON(r) {
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("emulation request: %v", err)
			}
		} else {
			var p protocol.EmulationRequest
			if err := p.UnmarshalCF(body); err != nil {
				t.Errorf("emulation request: %v", err)
			}
			req.Session, req.Node, req.Data = p.Session, p.Node, string(p.Data)
		}
		if req.Session != "session" || req.Node != "node" {
			t.Errorf("wrong session %q or node %q", req.Session, req.Node)
		}
		cmds := decodeCommands(isJSON(r), []byte(req.Data))
		s.mu.Lock()
		s.emulation = append(s.emulation, cmds)
		s.largest = max(s.largest, len(body))
		s.mu.Unlock()
		if s.onEmulation != nil && s.onEmulation(w, r, cmds) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
		for _, cmd := range cmds {
			reply := &protocol.Reply{Id: cmd.Id}
			switch {
			case cmd.Subscribe != nil:
				reply.Subscribe = &protocol.SubscribeResult{}
			case cmd.Unsubscribe != nil:
				reply.Unsubscribe = &protocol.UnsubscribeResult{}
			case cmd.Rpc != nil:
				reply.Rpc = &protocol.RPCResult{Data: cmd.Rpc.Data}
			default:
				continue
			}
			s.send(encodeReplies(isJSON(r), reply))
		}
	})
	upgrader := websocket.Upgrader{Subprotocols: []string{"centrifuge-protobuf"}}
	mux.HandleFunc("/connection/websocket", func(w http.ResponseWriter, r *http.Request) {
		s.try("websocket")
		if s.onWebsocket != nil && s.onWebsocket(w, r) {
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		reply := &protocol.Reply{Id: decodeCommands(false, data)[0].Id, Connect: &protocol.ConnectResult{Client: "c", Ping: 25}}
		_ = conn.WriteMessage(websocket.BinaryMessage, encodeReplies(false, reply))
		_, _, _ = conn.ReadMessage()
	})
	s.Server = httptest.NewServer(mux)
	// Cleanups run in reverse order: the client, made later, is closed first.
	t.Cleanup(s.Close)
	return s
}

func (s *fakeStreamServer) try(transport string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tried = append(s.tried, transport)
	s.triedAt = append(s.triedAt, time.Now())
}

func (s *fakeStreamServer) attempts() ([]string, []time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.tried...), append([]time.Time(nil), s.triedAt...)
}

func (s *fakeStreamServer) send(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out <- data
}

func (s *fakeStreamServer) endStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.end)
}

func (s *fakeStreamServer) commands() (cmds []*protocol.Command) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, batch := range s.emulation {
		cmds = append(cmds, batch...)
	}
	return cmds
}

func (s *fakeStreamServer) streamURL() string { return s.URL + "/connection/http_stream" }
func (s *fakeStreamServer) wsURL() string {
	return "ws" + strings.TrimPrefix(s.URL, "http") + "/connection/websocket"
}

type clientEvents struct {
	connected    chan ConnectedEvent
	connecting   chan ConnectingEvent
	disconnected chan DisconnectedEvent
	errors       chan error
}

func streamClient(t *testing.T, json bool, endpoint string, config Config) (*Client, clientEvents) {
	create := NewProtobufClient
	if json {
		create = NewJsonClient
	}
	client := create(endpoint, config)
	t.Cleanup(client.Close)
	e := clientEvents{make(chan ConnectedEvent, 100), make(chan ConnectingEvent, 100), make(chan DisconnectedEvent, 100), make(chan error, 1000)}
	client.OnConnected(func(ev ConnectedEvent) { e.connected <- ev })
	client.OnConnecting(func(ev ConnectingEvent) { e.connecting <- ev })
	client.OnDisconnected(func(ev DisconnectedEvent) { e.disconnected <- ev })
	client.OnError(func(ev ErrorEvent) { e.errors <- ev.Error })
	return client, e
}

func bothFormats(t *testing.T, fn func(t *testing.T, json bool)) {
	t.Run("json", func(t *testing.T) { fn(t, true) })
	t.Run("protobuf", func(t *testing.T) { fn(t, false) })
}

func TestHTTPStream(t *testing.T) {
	bothFormats(t, func(t *testing.T, json bool) {
		s := newFakeStreamServer(t)
		client, events := streamClient(t, json, s.streamURL(), Config{Header: http.Header{"X-Test": {"1"}}})
		s.onEmulation = func(_ http.ResponseWriter, r *http.Request, _ []*protocol.Command) bool {
			if r.Header.Get("X-Test") != "1" {
				t.Error("no custom header")
			}
			return false
		}
		if err := client.Connect(); err != nil {
			t.Fatal(err)
		}
		if e := waitCh(t, events.connected, "connected"); e.Transport != TransportHTTPStream {
			t.Fatalf("unexpected transport %q", e.Transport)
		}
		sub, _ := client.NewSubscription("ch")
		subscribed := make(chan SubscribedEvent, 1)
		sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
		publications := make(chan PublicationEvent, 10)
		sub.OnPublication(func(e PublicationEvent) { publications <- e })
		_ = sub.Subscribe()
		waitCh(t, subscribed, "subscribed")

		// Characters that JSON in a JSON string must keep.
		data := `{"a":"<\"\\\n\u2028é>"}`
		data = strings.ReplaceAll(data, "\n", `\n`)
		res, err := client.RPC(context.Background(), "m", []byte(data))
		if err != nil || string(res.Data) != data {
			t.Fatalf("unexpected RPC result %q, error %v", res.Data, err)
		}

		// Messages split anywhere, blank lines between them, and a large one.
		large := `"` + strings.Repeat("x", 300_000) + `"`
		pub := func(data string) []byte {
			return encodeReplies(json, &protocol.Reply{Push: &protocol.Push{Channel: "ch", Pub: &protocol.Publication{Data: []byte(data)}}})
		}
		small := bytes.Join([][]byte{pub(`"1"`), pub(`"2"`)}, nil)
		if json {
			small = bytes.ReplaceAll(small, []byte("\n"), []byte("\n\r\n\n"))
		}
		for _, b := range small {
			s.send([]byte{b})
		}
		s.send(pub(large))
		for _, want := range []string{`"1"`, `"2"`, large} {
			if p := waitCh(t, publications, "publication"); string(p.Data) != want {
				t.Fatalf("unexpected publication of %d bytes", len(p.Data))
			}
		}

		s.endStream()
		if e := waitCh(t, events.connecting, "connecting"); e.Code != connectingConnectCalled {
			t.Fatalf("unexpected code %d", e.Code)
		}
		if e := waitCh(t, events.connecting, "connecting"); e.Code != connectingTransportClosed {
			t.Fatalf("unexpected code %d", e.Code)
		}
		waitCh(t, events.connected, "connected again")
		waitCh(t, subscribed, "subscribed again")
	})
}

// Commands take effect in the order they were made, though each is a request,
// and are sent together only as far as they fit in a request.
func TestHTTPStreamCommandsInOrder(t *testing.T) {
	bothFormats(t, func(t *testing.T, json bool) {
		s := newFakeStreamServer(t)
		s.onEmulation = func(http.ResponseWriter, *http.Request, []*protocol.Command) bool {
			time.Sleep(5 * time.Millisecond) // more commands gather meanwhile
			return false
		}
		client, events := streamClient(t, json, s.streamURL(), Config{})
		_ = client.Connect()
		waitCh(t, events.connected, "connected")
		// Quotes double in the JSON request.
		payload := func(i int) string { return fmt.Sprintf(`{"n":%d,"p":"%s"}`, i, strings.Repeat(`\"`, 5000)) }
		const n = 60
		for i := range n {
			if err := client.Send(context.Background(), []byte(payload(i))); err != nil {
				t.Fatal(err)
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for len(s.commands()) < n && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		cmds := s.commands()
		if len(cmds) != n {
			t.Fatalf("expected %d commands, got %d", n, len(cmds))
		}
		for i, cmd := range cmds {
			if string(cmd.Send.Data) != payload(i) {
				t.Fatalf("command %d is out of order", i)
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.largest > 64*1024 {
			t.Fatalf("a request of %d bytes", s.largest)
		}
		if len(s.emulation) == n {
			t.Fatal("waiting commands were not sent together")
		}
	})
}

func TestHTTPStreamUndeliveredCommand(t *testing.T) {
	for _, tt := range []struct {
		status       int
		reconnect    bool
		disconnected bool
	}{
		{status: 404, reconnect: true},
		{status: 500, reconnect: true},
		{status: 503, reconnect: true},
		{status: 302, reconnect: true},
		{status: 401, reconnect: true},
		{status: 403, reconnect: true},
		{status: 413, disconnected: true},
		{status: 400},
		{status: 429},
	} {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			s := newFakeStreamServer(t)
			s.onEmulation = func(w http.ResponseWriter, _ *http.Request, _ []*protocol.Command) bool {
				w.Header().Set("Location", s.URL+"/elsewhere")
				w.WriteHeader(tt.status)
				return true
			}
			client, events := streamClient(t, false, s.streamURL(), Config{ReadTimeout: 300 * time.Millisecond})
			_ = client.Connect()
			waitCh(t, events.connected, "connected")
			waitCh(t, events.connecting, "connecting")
			_, err := client.RPC(context.Background(), "m", nil)
			switch {
			case tt.reconnect:
				if !errors.Is(err, ErrClientDisconnected) {
					t.Fatalf("unexpected error %v", err)
				}
				if e := waitCh(t, events.connecting, "connecting"); e.Code != connectingTransportClosed {
					t.Fatalf("unexpected code %d", e.Code)
				}
				waitCh(t, events.connected, "connected again")
			case tt.disconnected:
				if !errors.Is(err, ErrClientDisconnected) {
					t.Fatalf("unexpected error %v", err)
				}
				if e := waitCh(t, events.disconnected, "disconnected"); e.Code != disconnectMessageSizeLimit {
					t.Fatalf("unexpected code %d", e.Code)
				}
			default:
				if !errors.Is(err, ErrTimeout) {
					t.Fatalf("unexpected error %v", err)
				}
				if state := client.State(); state != StateConnected {
					t.Fatalf("unexpected state %s", state)
				}
			}
		})
	}
}

// A request that hangs ends the connection after the timeout, and Close ends all
// requests at once.
func TestHTTPStreamHungRequests(t *testing.T) {
	s := newFakeStreamServer(t)
	ended := make(chan struct{}, 10)
	s.onEmulation = func(_ http.ResponseWriter, r *http.Request, _ []*protocol.Command) bool {
		<-r.Context().Done()
		ended <- struct{}{}
		return true
	}
	s.onStream = func(_ http.ResponseWriter, r *http.Request) bool {
		go func() { <-r.Context().Done(); ended <- struct{}{} }()
		return false
	}
	client, events := streamClient(t, false, s.streamURL(), Config{ReadTimeout: 200 * time.Millisecond})
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	_ = client.Send(context.Background(), []byte("x"))
	waitCh(t, events.connected, "connected again")
	waitCh(t, ended, "end of the old request")
	waitCh(t, ended, "end of the old stream")

	_ = client.Send(context.Background(), []byte("x"))
	time.Sleep(20 * time.Millisecond)
	client.Close()
	waitCh(t, ended, "end of the request")
	waitCh(t, ended, "end of the stream")
}

// The server's disconnect comes as a message, which must work before the reply
// to connect too.
func TestHTTPStreamDisconnectCode(t *testing.T) {
	bothFormats(t, func(t *testing.T, json bool) {
		disconnect := func(code uint32) []byte {
			return encodeReplies(json, &protocol.Reply{Push: &protocol.Push{Disconnect: &protocol.Disconnect{Code: code, Reason: "r"}}})
		}
		s := newFakeStreamServer(t)
		var first atomic.Bool
		s.onStream = func(w http.ResponseWriter, _ *http.Request) bool {
			if first.CompareAndSwap(false, true) {
				_, _ = w.Write(disconnect(3500))
				return true
			}
			return false
		}
		client, events := streamClient(t, json, s.streamURL(), Config{})
		_ = client.Connect()
		if e := waitCh(t, events.disconnected, "disconnected"); e.Code != 3500 || e.Reason != "r" {
			t.Fatalf("unexpected event %+v", e)
		}
		_ = client.Connect()
		waitCh(t, events.connected, "connected")
		s.send(disconnect(3001))
		waitCh(t, events.connecting, "connecting")
		waitCh(t, events.connecting, "connecting")
		if e := waitCh(t, events.connecting, "connecting"); e.Code != 3001 {
			t.Fatalf("unexpected event %+v", e)
		}
		waitCh(t, events.connected, "connected")
		s.send(disconnect(3501))
		if e := waitCh(t, events.disconnected, "disconnected"); e.Code != 3501 {
			t.Fatalf("unexpected event %+v", e)
		}
	})
}

// A stream that works while commands don't get through is not a working
// connection: the delay keeps growing. A ping proves that it works.
func TestHTTPStreamBackoffWithoutCommands(t *testing.T) {
	s := newFakeStreamServer(t)
	s.onEmulation = func(w http.ResponseWriter, _ *http.Request, _ []*protocol.Command) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	client, events := streamClient(t, false, s.streamURL(), Config{MinReconnectDelay: time.Millisecond, MaxReconnectDelay: 2 * time.Millisecond})
	attempts := func() int {
		client.mu.Lock()
		defer client.mu.Unlock()
		return client.reconnectAttempts
	}
	_ = client.Connect()
	for i := range 3 {
		waitCh(t, events.connected, "connected")
		if n := attempts(); n != i {
			t.Fatalf("%d failed attempts counted, expected %d", n, i)
		}
		_ = client.Send(context.Background(), []byte("x"))
	}
	waitCh(t, events.connected, "connected")
	s.send(encodeReplies(false, &protocol.Reply{}))
	s.endStream()
	waitCh(t, events.connected, "connected")
	if n := attempts(); n != 1 {
		t.Fatalf("%d failed attempts counted after a ping, expected 1", n)
	}
}

func TestHTTPStreamConnectReturnsError(t *testing.T) {
	s := newFakeStreamServer(t)
	s.onStream = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	client, events := streamClient(t, false, s.streamURL(), Config{MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
	if err := client.Connect(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("unexpected error %v", err)
	}
	var transportErr TransportError
	if err := waitCh(t, events.errors, "error"); !errors.As(err, &transportErr) {
		t.Fatalf("unexpected error %v", err)
	}
	if state := client.State(); state != StateConnecting {
		t.Fatalf("unexpected state %s", state)
	}
}

func refuse(w http.ResponseWriter, _ *http.Request) bool {
	w.WriteHeader(http.StatusForbidden)
	return true
}

func TestFallback(t *testing.T) {
	loginPage := func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>Please log in to use this network</body></html>\n")
		return true
	}
	// A delay long enough to fail the test if the client waited for it.
	config := func(fallbacks ...TransportEndpoint) Config {
		return Config{Fallbacks: fallbacks, MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute}
	}
	check := func(t *testing.T, s *fakeStreamServer, events clientEvents, want ...string) {
		t.Helper()
		if e := waitCh(t, events.connected, "connected"); string(e.Transport) != want[len(want)-1] {
			t.Fatalf("connected with %q", e.Transport)
		}
		if tried, _ := s.attempts(); fmt.Sprint(tried) != fmt.Sprint(want) {
			t.Fatalf("tried %v, expected %v", tried, want)
		}
	}
	t.Run("websocket_refused", func(t *testing.T) {
		s := newFakeStreamServer(t)
		s.onWebsocket = refuse
		client, events := streamClient(t, false, s.wsURL(), config(TransportEndpoint{TransportHTTPStream, s.streamURL()}))
		_ = client.Connect()
		check(t, s, events, "websocket", "http_stream")
	})
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"refused": refuse, "login_page": loginPage,
		"empty": func(http.ResponseWriter, *http.Request) bool { return true },
		"hangs": func(_ http.ResponseWriter, r *http.Request) bool {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return true
		},
	} {
		t.Run("stream_"+name, func(t *testing.T) {
			bothFormats(t, func(t *testing.T, json bool) {
				s := newFakeStreamServer(t)
				s.onStream = answer
				if json {
					// The fake's WebSocket has Protobuf only.
					s.onWebsocket = refuse
				}
				c := config(TransportEndpoint{TransportWebsocket, s.wsURL()})
				c.ReadTimeout = 200 * time.Millisecond
				client, events := streamClient(t, json, s.streamURL(), c)
				_ = client.Connect()
				if !json {
					check(t, s, events, "http_stream", "websocket")
					return
				}
				_ = waitCh(t, events.errors, "error")
				_ = waitCh(t, events.errors, "second error")
				if tried, _ := s.attempts(); fmt.Sprint(tried) != "[http_stream websocket]" {
					t.Fatalf("tried %v", tried)
				}
			})
		})
	}
	t.Run("kept_once_reached", func(t *testing.T) {
		s := newFakeStreamServer(t)
		s.onWebsocket = refuse
		c := config(TransportEndpoint{TransportHTTPStream, s.streamURL()})
		c.MinReconnectDelay, c.MaxReconnectDelay = time.Millisecond, 2*time.Millisecond
		client, events := streamClient(t, false, s.wsURL(), c)
		_ = client.Connect()
		check(t, s, events, "websocket", "http_stream")
		var fails atomic.Int32
		s.onStream = func(w http.ResponseWriter, r *http.Request) bool {
			return fails.Add(1) <= 3 && refuse(w, r)
		}
		s.endStream()
		check(t, s, events, "websocket", "http_stream", "http_stream", "http_stream", "http_stream", "http_stream")
		// The app's Connect starts from the main endpoint again.
		_ = client.Disconnect()
		_ = client.Connect()
		check(t, s, events, "websocket", "http_stream", "http_stream", "http_stream", "http_stream", "http_stream", "websocket", "http_stream")
	})
	t.Run("server_error_keeps_transport", func(t *testing.T) {
		s := newFakeStreamServer(t)
		var first atomic.Bool
		s.onStream = func(w http.ResponseWriter, _ *http.Request) bool {
			if first.CompareAndSwap(false, true) {
				_, _ = w.Write(encodeReplies(false, &protocol.Reply{Id: 1, Error: &protocol.Error{Code: 100, Message: "internal", Temporary: true}}))
				return true
			}
			return false
		}
		c := config(TransportEndpoint{TransportWebsocket, s.wsURL()})
		c.MinReconnectDelay, c.MaxReconnectDelay = time.Millisecond, 2*time.Millisecond
		client, events := streamClient(t, false, s.streamURL(), c)
		_ = client.Connect()
		check(t, s, events, "http_stream", "http_stream")
	})
	t.Run("delay_after_first_round", func(t *testing.T) {
		s := newFakeStreamServer(t)
		s.onWebsocket, s.onStream = refuse, refuse
		c := config(TransportEndpoint{TransportHTTPStream, s.streamURL()}, TransportEndpoint{TransportWebsocket, s.wsURL()})
		client, events := streamClient(t, false, s.wsURL(), c)
		client.reconnectStrategy = fixedDelay(300 * time.Millisecond)
		_ = client.Connect()
		for range 5 {
			_ = waitCh(t, events.errors, "error")
		}
		tried, at := s.attempts()
		if fmt.Sprint(tried[:5]) != "[websocket http_stream websocket websocket http_stream]" {
			t.Fatalf("tried %v", tried)
		}
		for i := 1; i < 5; i++ {
			if delay := at[i].Sub(at[i-1]); (delay >= 250*time.Millisecond) != (i >= 3) {
				t.Fatalf("attempt %d came after %s", i, delay)
			}
		}
	})
}

type fixedDelay time.Duration

func (d fixedDelay) timeBeforeNextAttempt(int) time.Duration { return time.Duration(d) }

func TestTransportConfigValidation(t *testing.T) {
	const ws, stream = "ws://h/connection/websocket", "https://h/connection/http_stream"
	for _, tt := range []struct {
		endpoint string
		config   Config
		ok       bool
	}{
		{endpoint: ws, ok: true},
		{endpoint: stream, ok: true},
		{endpoint: "http://"},
		{endpoint: "h/connection"},
		{endpoint: ws, config: Config{Fallbacks: []TransportEndpoint{{TransportHTTPStream, stream}}}, ok: true},
		{endpoint: stream, config: Config{Fallbacks: []TransportEndpoint{{TransportWebsocket, ws}}}, ok: true},
		{endpoint: ws, config: Config{Fallbacks: []TransportEndpoint{{TransportWebsocket, stream}}}},
		{endpoint: ws, config: Config{Fallbacks: []TransportEndpoint{{TransportHTTPStream, ws}}}},
		{endpoint: ws, config: Config{Fallbacks: []TransportEndpoint{{"", stream}}}},
		{endpoint: stream, config: Config{EmulationEndpoint: "/emulation"}},
		{endpoint: stream, config: Config{EmulationEndpoint: "https://h/x/emulation"}, ok: true},
	} {
		func() {
			defer func() {
				if r := recover(); (r == nil) != tt.ok {
					t.Errorf("%s, %+v: %v", tt.endpoint, tt.config.Fallbacks, r)
				}
			}()
			NewJsonClient(tt.endpoint, tt.config).Close()
		}()
	}
}

// Against Centrifugo of docker-compose.yml.
func TestHTTPStreamRealServer(t *testing.T) {
	bothFormats(t, func(t *testing.T, json bool) {
		client, events := streamClient(t, json, "ws://localhost:1/connection/websocket", Config{
			Fallbacks: []TransportEndpoint{{TransportHTTPStream, "http://localhost:8000/connection/http_stream"}},
		})
		_ = client.Connect()
		if e := waitCh(t, events.connected, "connected"); e.Transport != TransportHTTPStream {
			t.Fatalf("unexpected transport %q", e.Transport)
		}
		sub, _ := client.NewSubscription(fmt.Sprintf("stream_%d", time.Now().UnixNano()))
		subscribed := make(chan SubscribedEvent, 10)
		sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
		publications := make(chan PublicationEvent, 100)
		sub.OnPublication(func(e PublicationEvent) { publications <- e })
		_ = sub.Subscribe()
		waitCh(t, subscribed, "subscribed")
		for i := range 20 {
			want := fmt.Sprintf(`{"n":%d,"text":"\"<é>\""}`, i)
			if _, err := sub.Publish(context.Background(), []byte(want)); err != nil {
				t.Fatal(err)
			}
			if p := waitCh(t, publications, "publication"); string(p.Data) != want {
				t.Fatalf("expected %s, got %s", want, p.Data)
			}
		}
		client.handleDisconnect(&disconnect{Code: connectingTransportClosed, Reconnect: true})
		if e := waitCh(t, subscribed, "subscribed again"); !e.Recovered {
			t.Fatal("not recovered")
		}
	})
}

func hang(_ http.ResponseWriter, r *http.Request) bool {
	_, _ = io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
	return true
}

// Connect waits for the server's answer. When none comes, the error is reported
// only after the wait has ended: OnError can't run while Connect blocks the
// handler it was called from, or holds a lock that OnError needs.
func TestHTTPStreamConnectInHandlerWithHungServer(t *testing.T) {
	s := newFakeStreamServer(t)
	var streams atomic.Int32
	s.onStream = func(w http.ResponseWriter, r *http.Request) bool {
		return streams.Add(1) == 2 && hang(w, r)
	}
	client, events := streamClient(t, false, s.streamURL(), Config{ReadTimeout: 200 * time.Millisecond})
	result := make(chan error, 1)
	client.OnDisconnected(func(DisconnectedEvent) { result <- client.Connect() })
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	s.send(encodeReplies(false, &protocol.Reply{Push: &protocol.Push{Disconnect: &protocol.Disconnect{Code: 3500}}}))
	if err := waitCh(t, result, "Connect to return"); !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected a timeout, got %v", err)
	}
	waitCh(t, events.connected, "connected again")
}

// The TLS config belongs to the application, and the WebSocket dialer uses it
// too: with the h2 of HTTP streaming in it no WebSocket could be opened.
func TestHTTPStreamKeepsTLSConfig(t *testing.T) {
	s := newFakeStreamServer(t)
	var once atomic.Bool
	s.onStream = func(w http.ResponseWriter, r *http.Request) bool {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		return once.CompareAndSwap(false, true) && refuse(w, r)
	}
	srv := httptest.NewUnstartedServer(s.Config.Handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	tlsConfig := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.NextProtos = nil
	client, events := streamClient(t, false, srv.URL+"/connection/http_stream", Config{
		TLSConfig: tlsConfig,
		Fallbacks: []TransportEndpoint{{TransportWebsocket, "wss" + strings.TrimPrefix(srv.URL, "https") + "/connection/websocket"}},
	})
	_ = client.Connect()
	if e := waitCh(t, events.connected, "connected"); e.Transport != TransportWebsocket {
		t.Fatalf("unexpected transport %q", e.Transport)
	}
	if len(tlsConfig.NextProtos) != 0 {
		t.Fatalf("the application's TLS config was changed: %v", tlsConfig.NextProtos)
	}
	// And streaming over HTTP/2 works.
	streaming, events := streamClient(t, false, srv.URL+"/connection/http_stream", Config{TLSConfig: tlsConfig})
	_ = streaming.Connect()
	waitCh(t, events.connected, "connected over HTTP/2")
	if _, err := streaming.RPC(context.Background(), "m", []byte("x")); err != nil {
		t.Fatal(err)
	}
}

// A command written after the server said to stop, but before the client has
// handled it, must not turn it into a reconnect.
func TestHTTPStreamStopWhileWriting(t *testing.T) {
	for name, write := range map[string]func(*Client, *Subscription){
		"send":        func(client *Client, _ *Subscription) { _ = client.Send(context.Background(), []byte("x")) },
		"unsubscribe": func(_ *Client, sub *Subscription) { _ = sub.Unsubscribe() },
	} {
		t.Run(name, func(t *testing.T) {
			s := newFakeStreamServer(t)
			client, events := streamClient(t, false, s.streamURL(), Config{})
			client.OnMessage(func(MessageEvent) {
				// Until the transport has read the disconnect that follows.
				client.mu.RLock()
				stream := client.transport.(*httpStreamTransport)
				client.mu.RUnlock()
				<-stream.ctx.Done()
				sub, _ := client.GetSubscription("ch")
				write(client, sub)
				time.Sleep(20 * time.Millisecond)
			})
			_ = client.Connect()
			waitCh(t, events.connected, "connected")
			waitCh(t, events.connecting, "connecting")
			sub, _ := client.NewSubscription("ch")
			subscribed := make(chan SubscribedEvent, 1)
			sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
			_ = sub.Subscribe()
			waitCh(t, subscribed, "subscribed")
			s.send(encodeReplies(false,
				&protocol.Reply{Push: &protocol.Push{Message: &protocol.Message{Data: []byte("m")}}},
				&protocol.Reply{Push: &protocol.Push{Disconnect: &protocol.Disconnect{Code: 3500, Reason: "stop"}}},
			))
			select {
			case e := <-events.disconnected:
				if e.Code != 3500 {
					t.Fatalf("unexpected event %+v", e)
				}
			case e := <-events.connecting:
				t.Fatalf("reconnects instead of stopping: %+v", e)
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for disconnected")
			}
		})
	}
}

// A connect refused as too large stops the client, also when OnError takes longer
// than the timeout of the connect.
func TestHTTPStreamTooLargeConnectWithSlowHandler(t *testing.T) {
	s := newFakeStreamServer(t)
	s.onStream = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return true
	}
	client, events := streamClient(t, false, s.streamURL(), Config{ReadTimeout: 50 * time.Millisecond, MinReconnectDelay: time.Millisecond, MaxReconnectDelay: 2 * time.Millisecond})
	var errs atomic.Int32
	client.OnError(func(ErrorEvent) {
		errs.Add(1)
		time.Sleep(150 * time.Millisecond)
	})
	if err := client.Connect(); err == nil {
		t.Fatal("no error from Connect")
	}
	if e := waitCh(t, events.disconnected, "disconnected"); e.Code != 3 {
		t.Fatalf("unexpected event %+v", e)
	}
	if tried, _ := s.attempts(); len(tried) != 1 || errs.Load() != 1 {
		t.Fatalf("%d attempts, %d errors, expected 1 and 1", len(tried), errs.Load())
	}
}

func TestHTTPStreamUndecodableData(t *testing.T) {
	bothFormats(t, func(t *testing.T, json bool) {
		s := newFakeStreamServer(t)
		client, events := streamClient(t, json, s.streamURL(), Config{})
		_ = client.Connect()
		waitCh(t, events.connected, "connected")
		waitCh(t, events.connecting, "connecting")
		s.send([]byte("\x03<h>\n"))
		if e := waitCh(t, events.connecting, "connecting"); e.Code != connectingTransportClosed {
			t.Fatalf("unexpected event %+v", e)
		}
		waitCh(t, events.connected, "connected again")
		if len(events.errors) != 1 {
			t.Fatalf("%d errors reported, expected 1", len(events.errors))
		}
	})
}

func TestConnectStartsWithMinimumDelay(t *testing.T) {
	s := newFakeStreamServer(t)
	client, events := streamClient(t, false, s.streamURL(), Config{})
	client.mu.Lock()
	client.reconnectAttempts = 6
	client.mu.Unlock()
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.reconnectAttempts != 0 {
		t.Fatalf("%d failed attempts counted", client.reconnectAttempts)
	}
}

func TestHTTPStreamAnswerProvesConnection(t *testing.T) {
	s := newFakeStreamServer(t)
	client, events := streamClient(t, false, s.streamURL(), Config{MinReconnectDelay: time.Millisecond, MaxReconnectDelay: 2 * time.Millisecond})
	_ = client.Connect()
	for range 2 {
		waitCh(t, events.connected, "connected")
		if _, err := client.RPC(context.Background(), "m", []byte("x")); err != nil {
			t.Fatal(err)
		}
		s.endStream()
	}
	waitCh(t, events.connected, "connected")
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.reconnectAttempts != 1 {
		t.Fatalf("%d failed attempts counted, expected 1", client.reconnectAttempts)
	}
}

func TestEmulationEndpoint(t *testing.T) {
	s := newFakeStreamServer(t)
	var used atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used.Store(r.URL.Path == "/custom/emulation")
		r.URL.Path = "/emulation"
		s.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	client, events := streamClient(t, false, s.streamURL(), Config{EmulationEndpoint: srv.URL + "/custom/emulation"})
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	if _, err := client.RPC(context.Background(), "m", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if !used.Load() {
		t.Fatal("Config.EmulationEndpoint was not used")
	}
}

// Something in the way can answer with data that decodes as a reply, or redirect
// to a page: neither is the server.
func TestHTTPStreamForeignAnswer(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"decodes": func(w http.ResponseWriter, _ *http.Request) bool { _, _ = io.WriteString(w, "{}\n"); return true },
		"redirect": func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.RawQuery != "" {
				return false // works, if the redirect is followed
			}
			http.Redirect(w, r, r.URL.Path+"?page", http.StatusTemporaryRedirect)
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newFakeStreamServer(t)
			s.onStream, s.onWebsocket = answer, refuse
			client, events := streamClient(t, true, s.streamURL(), Config{
				MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute,
				Fallbacks: []TransportEndpoint{{TransportWebsocket, s.wsURL()}},
			})
			_ = client.Connect()
			_ = waitCh(t, events.errors, "error")
			_ = waitCh(t, events.errors, "second error")
			if tried, _ := s.attempts(); fmt.Sprint(tried) != "[http_stream websocket]" {
				t.Fatalf("tried %v", tried)
			}
		})
	}
}

func TestHTTPStreamCloseClosesConnections(t *testing.T) {
	s := newFakeStreamServer(t)
	var open atomic.Int32
	client, events := streamClient(t, false, s.streamURL(), Config{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			open.Add(1)
			return &countedConn{Conn: conn, open: &open}, nil
		},
	})
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	if _, err := client.RPC(context.Background(), "m", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if n := open.Load(); n != 2 {
		t.Fatalf("expected 2 connections, got %d", n)
	}
	client.Close()
	for deadline := time.Now().Add(time.Second); open.Load() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections left open", open.Load())
		}
	}
}

type countedConn struct {
	net.Conn
	open *atomic.Int32
	once sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.open.Add(-1) })
	return c.Conn.Close()
}

// With fallbacks a failure of one transport is no failure of Connect, which
// doesn't wait for the server at all.
func TestConnectWithFallbacksDoesNotWait(t *testing.T) {
	s := newFakeStreamServer(t)
	release := make(chan struct{})
	s.onWebsocket = func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		return refuse(w, r)
	}
	client, events := streamClient(t, false, s.wsURL(), Config{
		HandshakeTimeout: 10 * time.Second,
		Fallbacks:        []TransportEndpoint{{TransportHTTPStream, s.streamURL()}},
	})
	// Also without waiting for event handlers, which may need the caller's lock.
	handler := make(chan struct{})
	client.OnConnecting(func(ConnectingEvent) { <-handler })
	result := make(chan error, 1)
	go func() { result <- client.Connect() }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(handler)
		t.Fatal("Connect waits")
	}
	if state := client.State(); state != StateConnecting {
		t.Fatalf("unexpected state %s", state)
	}
	close(handler)
	close(release)
	if e := waitCh(t, events.connected, "connected"); e.Transport != TransportHTTPStream {
		t.Fatalf("unexpected transport %q", e.Transport)
	}
	if len(events.errors) != 1 {
		t.Fatalf("%d errors reported, expected the one of WebSocket", len(events.errors))
	}
	client.Close()
	if err := client.Connect(); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("unexpected error %v", err)
	}
}

// A Disconnect right after Connect, which connects in the background, wins.
func TestDisconnectAfterConnectWithFallbacks(t *testing.T) {
	s := newFakeStreamServer(t)
	client, events := streamClient(t, false, s.wsURL(), Config{Fallbacks: []TransportEndpoint{{TransportHTTPStream, s.streamURL()}}})
	for range 50 {
		_ = client.Connect()
		_ = client.Disconnect()
		waitCh(t, events.disconnected, "disconnected")
	}
	time.Sleep(50 * time.Millisecond)
	if state := client.State(); state != StateDisconnected {
		t.Fatalf("unexpected state %s", state)
	}
	_ = client.Connect()
	waitCh(t, events.connecting, "connecting")
	for client.State() != StateConnected {
		time.Sleep(time.Millisecond)
	}
}

func TestHTTPStreamUndeliveredCommandReported(t *testing.T) {
	s := newFakeStreamServer(t)
	tooLarge := func(w http.ResponseWriter, _ *http.Request, _ []*protocol.Command) bool {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return true
	}
	for _, tt := range []struct {
		name, endpoint, want string
		onEmulation          func(http.ResponseWriter, *http.Request, []*protocol.Command) bool
		stops                bool
	}{
		{name: "wrong_path", endpoint: s.URL + "/wrong", want: "404"},
		{name: "wrong_host", endpoint: "http://127.0.0.1:1/emulation", want: "refused"},
		{name: "too_large", endpoint: s.URL + "/emulation", want: "413", onEmulation: tooLarge, stops: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s.onEmulation = tt.onEmulation
			client, events := streamClient(t, false, s.streamURL(), Config{EmulationEndpoint: tt.endpoint, MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
			// The error comes before the event of the state it leads to.
			var order []string
			done := make(chan struct{})
			client.OnError(func(e ErrorEvent) {
				var transportErr TransportError
				if !errors.As(e.Error, &transportErr) || !strings.Contains(e.Error.Error(), tt.want) || !strings.Contains(e.Error.Error(), tt.endpoint) {
					t.Errorf("unexpected error %v", e.Error)
				}
				order = append(order, "error")
			})
			client.OnConnecting(func(e ConnectingEvent) {
				if e.Code != connectingConnectCalled {
					order = append(order, "connecting")
					close(done)
				}
			})
			client.OnDisconnected(func(DisconnectedEvent) {
				if tt.stops {
					order = append(order, "disconnected")
					close(done)
				}
			})
			_ = client.Connect()
			waitCh(t, events.connected, "connected")
			_ = client.Send(context.Background(), []byte("x"))
			waitCh(t, done, "end of the connection")
			want := "[error connecting]"
			if tt.stops {
				want = "[error disconnected]"
			}
			if fmt.Sprint(order) != want {
				t.Fatalf("got %v, expected %s", order, want)
			}
		})
	}
}

// The server ended the connection, so it also refuses a command. Whether to
// reconnect is in the stream, which a busy handler holds up.
func TestHTTPStreamStopWhenCommandRefused(t *testing.T) {
	for name, busy := range map[string]time.Duration{"handler_busy": 300 * time.Millisecond, "stop_comes_later": 0} {
		t.Run(name, func(t *testing.T) {
			s := newFakeStreamServer(t)
			message := &protocol.Reply{Push: &protocol.Push{Message: &protocol.Message{Data: []byte("m")}}}
			stop := &protocol.Reply{Push: &protocol.Push{Disconnect: &protocol.Disconnect{Code: 3500, Reason: "stop"}}}
			s.onEmulation = func(w http.ResponseWriter, _ *http.Request, _ []*protocol.Command) bool {
				w.WriteHeader(http.StatusNotFound)
				if busy == 0 {
					time.AfterFunc(20*time.Millisecond, func() { s.send(encodeReplies(false, stop)) })
				}
				return true
			}
			client, events := streamClient(t, false, s.streamURL(), Config{MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
			started := make(chan struct{}, 2)
			client.OnMessage(func(MessageEvent) {
				started <- struct{}{}
				time.Sleep(busy)
			})
			_ = client.Connect()
			waitCh(t, events.connected, "connected")
			waitCh(t, events.connecting, "connecting")
			if busy > 0 {
				s.send(encodeReplies(false, message, message, stop))
				waitCh(t, started, "message")
			}
			_ = client.Send(context.Background(), []byte("x"))
			select {
			case e := <-events.disconnected:
				if e.Code != 3500 {
					t.Fatalf("unexpected event %+v", e)
				}
			case e := <-events.connecting:
				t.Fatalf("reconnects instead of stopping: %+v", e)
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for disconnected")
			}
		})
	}
}

// Handlers that lag behind the messages don't keep a connection whose commands
// fail.
func TestHTTPStreamRefusedCommandWithBacklog(t *testing.T) {
	s := newFakeStreamServer(t)
	s.onEmulation = func(w http.ResponseWriter, _ *http.Request, _ []*protocol.Command) bool {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	client, events := streamClient(t, false, s.streamURL(), Config{MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
	client.OnMessage(func(MessageEvent) { time.Sleep(50 * time.Millisecond) })
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	waitCh(t, events.connecting, "connecting")
	for range 200 { // 10 seconds of work
		s.send(encodeReplies(false, &protocol.Reply{Push: &protocol.Push{Message: &protocol.Message{Data: []byte("m")}}}))
	}
	start := time.Now()
	if _, err := client.RPC(context.Background(), "m", nil); !errors.Is(err, ErrClientDisconnected) {
		t.Fatalf("unexpected error %v", err)
	}
	waitCh(t, events.connecting, "reconnect")
	if passed := time.Since(start); passed > 3*time.Second {
		t.Fatalf("the connection ended after %s", passed)
	}
}

// A handler that calls Connect may wait for the connection, so connecting can't
// wait for the handler.
func TestConnectWithFallbacksInHandler(t *testing.T) {
	s := newFakeStreamServer(t)
	client, events := streamClient(t, false, s.streamURL(), Config{Fallbacks: []TransportEndpoint{{TransportWebsocket, s.wsURL()}}})
	result := make(chan error, 1)
	client.OnDisconnected(func(DisconnectedEvent) {
		_ = client.Connect()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		result <- client.Send(ctx, []byte("x"))
	})
	_ = client.Connect()
	waitCh(t, events.connected, "connected")
	_ = client.Disconnect()
	if err := waitCh(t, result, "Send in the handler"); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPStreamDisconnectWhileConnectingReported(t *testing.T) {
	s := newFakeStreamServer(t)
	s.onStream = func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = w.Write(encodeReplies(false, &protocol.Reply{Push: &protocol.Push{Disconnect: &protocol.Disconnect{Code: 3001, Reason: "shutdown"}}}))
		return true
	}
	client, events := streamClient(t, false, s.streamURL(), Config{MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
	_ = client.Connect()
	if err := waitCh(t, events.errors, "error"); !strings.Contains(err.Error(), "3001") || !strings.Contains(err.Error(), "shutdown") {
		t.Fatalf("unexpected error %v", err)
	}
	if state := client.State(); state != StateConnecting {
		t.Fatalf("unexpected state %s", state)
	}
}
