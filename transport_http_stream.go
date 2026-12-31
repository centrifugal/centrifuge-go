package centrifuge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/centrifugal/protocol"
)

// maxEmulationBatch limits how many bytes of commands waiting to be sent go in
// one request. A JSON request carries them as a string, which can double their
// size, and the server's default limit of a request is 64 KB: commands that fit
// one by one must not be refused because they were sent together.
const maxEmulationBatch = 30 * 1024

// drainTimeout is how long the stream is still read for a disconnect code after
// commands could not be sent.
const drainTimeout = 100 * time.Millisecond

// httpStreamConfig configures HTTP streaming transport.
type httpStreamConfig struct {
	Proxy          func(*http.Request) (*url.URL, error)
	NetDialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	TLSConfig      *tls.Config
	// HandshakeTimeout limits the dial and the TLS handshake, each.
	HandshakeTimeout time.Duration
	// RequestTimeout limits a request that carries commands.
	RequestTimeout time.Duration
	CookieJar      http.CookieJar
	Header         http.Header
}

// httpStreamTransport receives replies in the response to one long request,
// whose body is the connect command. Other commands go in separate requests to
// the emulation endpoint, which the server connects with the stream.
//
// The requests with commands are sent one after another, each with all the
// commands that were written while the previous one was on its way. So commands
// take effect in the order they were written, as over WebSocket.
type httpStreamTransport struct {
	endpoint          string
	emulationEndpoint string
	protocolType      protocol.Type
	commandEncoder    protocol.CommandEncoder
	config            httpStreamConfig
	client            *http.Client
	replyCh           chan *protocol.Reply
	// ctx ends with the transport.
	ctx    context.Context
	cancel context.CancelFunc
	// openCh is closed when the server accepted the stream.
	openCh chan struct{}
	// wakeCh tells the sender about new commands in the queue.
	wakeCh chan struct{}
	// failedCh is closed when commands could not be sent. Replies aren't passed
	// to Read after that.
	failedCh chan struct{}

	// reached is set when a message of the protocol came from the server.
	reached atomic.Bool
	// confirmed is set when the server reacted to more than connect.
	confirmed atomic.Bool

	mu         sync.Mutex
	started    bool
	closed     bool
	queue      [][]byte
	conns      map[*httpStreamConn]struct{}
	disconnect *disconnect
}

// newHTTPStreamTransport creates the transport. Nothing is sent before the first
// Write, which must be the connect command.
func newHTTPStreamTransport(endpoint, emulationEndpoint string, protocolType protocol.Type, config httpStreamConfig) *httpStreamTransport {
	ctx, cancel := context.WithCancel(context.Background())
	t := &httpStreamTransport{
		endpoint:          endpoint,
		emulationEndpoint: emulationEndpoint,
		protocolType:      protocolType,
		commandEncoder:    newCommandEncoder(protocolType),
		config:            config,
		replyCh:           make(chan *protocol.Reply),
		ctx:               ctx,
		cancel:            cancel,
		openCh:            make(chan struct{}),
		wakeCh:            make(chan struct{}, 1),
		failedCh:          make(chan struct{}),
		conns:             make(map[*httpStreamConn]struct{}),
	}
	proxy := config.Proxy
	if proxy == nil {
		proxy = http.ProxyFromEnvironment
	}
	t.client = &http.Client{
		// Of this transport only, so that a new attempt never gets a connection
		// that has died, and Close can close all of them.
		Transport: &http.Transport{
			Proxy:       proxy,
			DialContext: t.dial,
			// A copy: h2 is added to its NextProtos.
			TLSClientConfig:     config.TLSConfig.Clone(),
			TLSHandshakeTimeout: config.HandshakeTimeout,
			ForceAttemptHTTP2:   true,
			// Compression can hold messages back.
			DisableCompression: true,
			// Shorter than usual in servers and proxies: a request must not go
			// into a connection that is being closed.
			IdleConnTimeout: 30 * time.Second,
		},
		Jar: config.CookieJar,
		// A redirect is an answer of something in the way, like any other status
		// that isn't 2xx.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return t
}

// httpStreamConn is a connection that Close of the transport closes.
type httpStreamConn struct {
	net.Conn
	t *httpStreamTransport
}

func (c *httpStreamConn) Close() error {
	c.t.mu.Lock()
	delete(c.t.conns, c)
	c.t.mu.Unlock()
	return c.Conn.Close()
}

func (t *httpStreamTransport) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	dial := t.config.NetDialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	ctx, cancel := context.WithTimeout(ctx, t.config.HandshakeTimeout)
	defer cancel()
	conn, err := dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	c := &httpStreamConn{Conn: conn, t: t}
	t.mu.Lock()
	closed := t.closed
	if !closed {
		t.conns[c] = struct{}{}
	}
	t.mu.Unlock()
	if closed {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	return c, nil
}

func (t *httpStreamTransport) transportType() TransportType { return TransportHTTPStream }

func (t *httpStreamTransport) reachedServer() bool { return t.reached.Load() }

func (t *httpStreamTransport) worksBothWays() bool { return t.confirmed.Load() }

func (t *httpStreamTransport) waitOpen() error {
	select {
	case <-t.openCh:
		return nil
	case <-t.ctx.Done():
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.disconnect == nil {
		return errTransportClosed
	}
	return t.disconnect.Err
}

// Close ends all requests, also those still waiting.
func (t *httpStreamTransport) Close() error {
	t.closeWith(nil)
	return nil
}

// closeWith closes the transport for the reason d, which Read then returns. The
// first reason counts.
func (t *httpStreamTransport) closeWith(d *disconnect) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.disconnect = d
	t.queue = nil
	conns := t.conns
	t.conns = make(map[*httpStreamConn]struct{})
	t.mu.Unlock()
	t.cancel()
	for c := range conns {
		_ = c.Conn.Close()
	}
}

func (t *httpStreamTransport) Read() (*protocol.Reply, *disconnect, error) {
	select {
	case reply := <-t.replyCh:
		return reply, nil, nil
	case <-t.ctx.Done():
		t.mu.Lock()
		defer t.mu.Unlock()
		return nil, t.disconnect, io.EOF
	}
}

// Write doesn't wait for the request: a command that can't be delivered ends the
// connection.
func (t *httpStreamTransport) Write(cmd *protocol.Command, _ time.Duration) error {
	data, err := t.commandEncoder.Encode(cmd)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return errTransportClosed
	}
	if !t.started {
		t.started = true
		go func() { t.closeWith(t.stream(data)) }()
		return nil
	}
	t.queue = append(t.queue, data)
	select {
	case t.wakeCh <- struct{}{}:
	default:
	}
	return nil
}

func (t *httpStreamTransport) post(ctx context.Context, endpoint string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, values := range t.config.Header {
		if http.CanonicalHeaderKey(name) == "Host" {
			if len(values) > 0 {
				req.Host = values[0]
			}
			continue
		}
		req.Header[name] = append([]string(nil), values...)
	}
	contentType := "application/json"
	if t.protocolType == protocol.TypeProtobuf {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", contentType)
	return t.client.Do(req)
}

func transportClosed(err error) *disconnect {
	return &disconnect{Code: connectingTransportClosed, Reason: "transport closed", Reconnect: true, Err: err}
}

// statusDisconnect tells how a response with a status that isn't 2xx ends the
// connection.
func statusDisconnect(resp *http.Response) *disconnect {
	// Like the errors of http.Client. The URL tells which of the endpoints it was.
	err := &url.Error{Op: "Post", URL: resp.Request.URL.Redacted(), Err: fmt.Errorf("unexpected HTTP status code: %d", resp.StatusCode)}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		// It would be too large again after a reconnect.
		return &disconnect{Code: disconnectMessageSizeLimit, Reason: "message size limit exceeded", Reconnect: false, Err: err}
	}
	return transportClosed(err)
}

// stream sends the connect command and reads the replies until the stream ends,
// and returns why it did.
func (t *httpStreamTransport) stream(connect []byte) *disconnect {
	resp, err := t.post(t.ctx, t.endpoint, connect)
	if err != nil {
		return transportClosed(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusDisconnect(resp)
	}
	close(t.openCh)

	reader := bufio.NewReader(resp.Body)
	for {
		data, err := t.readMessage(reader)
		if err != nil {
			if t.reached.Load() {
				err = nil
			} else {
				err = fmt.Errorf("stream ended before the reply to connect: %w", err)
			}
			return transportClosed(err)
		}
		if d := t.handleMessage(data); d != nil {
			return d
		}
	}
}

// readMessage returns the next message, with the length in front of it in the
// Protobuf format, as in a WebSocket frame.
func (t *httpStreamTransport) readMessage(reader *bufio.Reader) ([]byte, error) {
	if t.protocolType == protocol.TypeJSON {
		// A line without its end is a message that was cut.
		return reader.ReadBytes('\n')
	}
	length, err := binary.ReadUvarint(reader)
	if err != nil {
		return nil, err
	}
	if length > math.MaxInt32 {
		return nil, errors.New("message is too large")
	}
	// The buffer grows with what has arrived: the length can be anything if the
	// data isn't the protocol.
	var buf bytes.Buffer
	buf.Write(binary.AppendUvarint(nil, length))
	if _, err = io.CopyN(&buf, reader, int64(length)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// handleMessage passes the replies in data to Read. It returns a reason when the
// connection must end.
func (t *httpStreamTransport) handleMessage(data []byte) *disconnect {
	// A blank line has no replies.
	decoder := newReplyDecoder(t.protocolType, data)
	for {
		reply, err := decoder.Decode()
		if err == io.EOF {
			return nil
		}
		if err == nil && !t.reached.Load() && !startsStream(reply) {
			err = errors.New("not a reply to connect")
		}
		if err != nil {
			return badData("decode error", fmt.Errorf("decode error: %w", err))
		}
		connecting := !t.reached.Load()
		if !connecting {
			if reply.Id > 0 || reply.Push == nil {
				t.confirmed.Store(true)
			}
		} else {
			t.reached.Store(true)
			if reply.Connect != nil {
				go t.sendCommands(reply.Connect.Session, reply.Connect.Node)
			}
		}
		if reply.Push != nil && reply.Push.Disconnect != nil {
			// What the close code is over WebSocket, also before the reply to
			// connect.
			push := reply.Push.Disconnect
			d := &disconnect{Code: push.Code, Reason: push.Reason, Reconnect: reconnectAfter(push.Code)}
			if connecting && d.Reconnect {
				// No event tells about it: the client is connecting already.
				d.Err = fmt.Errorf("disconnected by the server before the reply to connect: code %d, reason %q", d.Code, d.Reason)
			}
			return d
		}
		select {
		case <-t.failedCh:
			continue
		default:
		}
		select {
		case t.replyCh <- reply:
		case <-t.failedCh:
		case <-t.ctx.Done():
			return nil
		}
	}
}

// startsStream reports whether reply can be the first one of a stream. Anything
// else comes from something in the way, such as a login page that happens to
// decode.
func startsStream(reply *protocol.Reply) bool {
	if reply.Id > 0 {
		return reply.Connect != nil || reply.Error != nil
	}
	return reply.Push != nil && reply.Push.Disconnect != nil
}

// sendCommands sends the queued commands until the transport is closed.
func (t *httpStreamTransport) sendCommands(session, node string) {
	for {
		batch := t.nextBatch()
		if batch == nil {
			select {
			case <-t.wakeCh:
				continue
			case <-t.ctx.Done():
				return
			}
		}
		if d := t.sendBatch(session, node, batch); d != nil {
			// The server refuses commands of a connection that it has just ended,
			// and the code in the stream tells whether to reconnect. Event handlers
			// may be far behind it, so nothing before it is delivered anymore.
			close(t.failedCh)
			select {
			case <-time.After(drainTimeout):
			case <-t.ctx.Done():
			}
			t.closeWith(d)
			return
		}
	}
}

// nextBatch takes commands from the queue: at least one, more as long as they
// fit in maxEmulationBatch.
func (t *httpStreamTransport) nextBatch() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.queue) == 0 {
		return nil
	}
	batch := t.queue[0]
	n := 1
	for ; n < len(t.queue) && len(batch)+1+len(t.queue[n]) <= maxEmulationBatch; n++ {
		if t.protocolType == protocol.TypeJSON {
			batch = append(batch, '\n')
		}
		batch = append(batch, t.queue[n]...)
	}
	clear(t.queue[:n])
	t.queue = t.queue[n:]
	return batch
}

func (t *httpStreamTransport) encodeEmulationRequest(session, node string, batch []byte) ([]byte, error) {
	if t.protocolType == protocol.TypeProtobuf {
		return (&protocol.EmulationRequest{Session: session, Node: node, Data: batch}).MarshalCF()
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(struct {
		Session string `json:"session"`
		Node    string `json:"node"`
		Data    string `json:"data"`
	}{session, node, string(batch)})
	return buf.Bytes(), err
}

// sendBatch returns a reason when the connection must end.
func (t *httpStreamTransport) sendBatch(session, node string, batch []byte) *disconnect {
	body, err := t.encodeEmulationRequest(session, node, batch)
	if err != nil {
		return transportClosed(err)
	}
	ctx, cancel := context.WithTimeout(t.ctx, t.config.RequestTimeout)
	defer cancel()
	resp, err := t.post(ctx, t.emulationEndpoint, body)
	if err != nil {
		return transportClosed(err)
	}
	// Read to its end, so that the connection can be used again.
	_, _ = io.CopyN(io.Discard, resp.Body, 64*1024)
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		return nil
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusTooManyRequests:
		// The calls in it end by their timeout: a reconnect would only add
		// requests.
		return nil
	}
	return statusDisconnect(resp)
}
