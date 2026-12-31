package centrifuge

import (
	"errors"
	"time"

	"github.com/centrifugal/protocol"
)

// errTransportClosed is returned by a transport that is closed already, whose
// Read returns the reason.
var errTransportClosed = errors.New("transport closed")

type transport interface {
	// Read should read new Reply messages from connection.
	// It should not be thread-safe as we will call it from one goroutine.
	Read() (*protocol.Reply, *disconnect, error)
	// Write should write Command to connection with specified write timeout.
	// It should not be thread-safe as we will call it from one goroutine.
	Write(cmd *protocol.Command, timeout time.Duration) error
	// Close should close connection and do all cleanups required.
	// It must be safe to call Close several times and concurrently with Read
	// and Write methods.
	Close() error
	// waitOpen waits until the server accepted the connection, and returns the
	// error if it could not be made, or errTransportClosed when the client closed
	// it before that.
	waitOpen() error
	// reachedServer reports whether the transport got through to the server.
	reachedServer() bool
	// worksBothWays reports whether commands are known to get through as well.
	worksBothWays() bool
	transportType() TransportType
}

// reconnectAfter reports whether the client reconnects after the server ended
// the connection with code.
func reconnectAfter(code uint32) bool {
	return code < 3500 || code >= 5000 || (code >= 4000 && code < 4500)
}
