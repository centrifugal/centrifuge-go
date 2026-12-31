[![GoDoc](https://pkg.go.dev/badge/centrifugal/centrifuge-go)](https://pkg.go.dev/github.com/centrifugal/centrifuge-go)

WebSocket and HTTP streaming client for [Centrifugo](https://github.com/centrifugal/centrifugo) server and [Centrifuge](https://github.com/centrifugal/centrifuge) library.

There is no v1 release of this library yet – API still evolves. At the moment patch version updates only contain backwards compatible changes, minor version updates can have backwards incompatible API changes.

Check out [client SDK API specification](https://centrifugal.dev/docs/transports/client_api) to learn how this SDK behaves. It's recommended to read that before starting to work with this SDK as the spec covers common SDK behavior - describes client and subscription state transitions, main options and methods. Also check out examples folder.

The features implemented by this SDK can be found in [SDK feature matrix](https://centrifugal.dev/docs/transports/client_sdk#sdk-feature-matrix).

> **The latest `centrifuge-go` is compatible with [Centrifugo](https://github.com/centrifugal/centrifugo) server v6, v5 and v4, and [Centrifuge](https://github.com/centrifugal/centrifuge) >= 0.25.0. For Centrifugo v2, Centrifugo v3 and Centrifuge < 0.25.0 you should use `centrifuge-go` v0.8.x.**

## HTTP streaming and fallbacks

By default, the client uses WebSocket. For networks where WebSocket doesn't work you can add other transports to try:

```go
client := centrifuge.NewJsonClient("wss://example.com/connection/websocket", centrifuge.Config{
    Fallbacks: []centrifuge.TransportEndpoint{
        {Transport: centrifuge.TransportHTTPStream, Endpoint: "https://example.com/connection/http_stream"},
    },
})
```

The client tries the main endpoint first, then the fallbacks in order. It keeps the first transport that reaches the server, until you call `Disconnect`. `ConnectedEvent.Transport` tells which one is in use.

With fallbacks, `Connect` doesn't wait: it returns `nil` at once and the client connects in the background. Failed attempts are reported to `OnError`. Without fallbacks, `Connect` returns the error of the first attempt, as before.

The next transport is tried when a connection can't be opened. A WebSocket connection that opens but then stays silent doesn't count: the client keeps trying WebSocket.

An `https://` (or `http://`) endpoint means HTTP streaming, so it can also be the main one, with or without a WebSocket fallback:

```go
client := centrifuge.NewJsonClient("https://example.com/connection/http_stream", centrifuge.Config{})
```

[HTTP streaming](https://centrifugal.dev/docs/transports/http_stream) must be enabled in the server. Messages from the server come in the response to one long request. Commands go in separate requests to the emulation endpoint, one request after another, so they keep their order. It's `/emulation` on the same host by default. Set `Config.EmulationEndpoint` if yours is different, for example when a proxy adds a prefix to the path. If the client connects and then keeps reconnecting, look at the error in `OnError`: it has the address and the status.

## Callbacks should not block

When using this SDK you should not block for a long time inside event handlers since handlers called synchronously by the SDK and block the connection read loop. The fact that the read loop is blocked also means that you can not issue blocking `Client` requests such as `Publish`, `RPC`, `History`, `Presence`, `PresenceStats` from the event handler code – this will result into a deadlock. Use a separate goroutine if you really need to issue a blocking call from inside an event handler.

I.e. this code is broken:

```go
client.OnMessage(func(e centrifuge.MessageEvent) {
    result, err := c.RPC(context.Background(), "method", []byte("{}"))
    if err != nil {
        log.Println(err)
        return
    }
    // Will never be called.
    log.Printf("RPC result: %s", string(result.Data))
})
```

This code is correct as it does not block event handler forever:

```go
client.OnMessage(func(e centrifuge.MessageEvent) {
    // When issue blocking requests from inside event handler we must use
    // a goroutine. Otherwise, we will ge a deadlock since the connection
    // read loop is blocked.
    go func() {
        result, err := c.RPC(context.Background(), "method", []byte("{}"))
        if err != nil {
            log.Println(err)
            return
        }
        log.Printf("RPC result: %s", string(result.Data))
    }()
})
```

You can find similar limitations in [eclipse/paho.mqtt.golang](https://github.com/eclipse/paho.mqtt.golang#common-problems). In short, this is caused by a challenging mix of asynchronous protocol, Go and callback approach. In the previous versions of this SDK we allowed blocking requests from within event handlers – but it contradicts with the real-time nature of Centrifugal ecosystem, because we had to use separate  callback queue, and that queue could grow huge without a reasonable way to backpressure (which we were not able to find).

If you are calling `Publish`, `RPC`, `History`, `Presence`, `PresenceStats` from the outside of event handler – you should not do any special care. Also, if you are calling your own blocking APIs from inside Centrifuge event handlers – you won't get the deadlock, but the read loop of the underlying connection will not proceed till the event handler returns.

## Run tests

Start Centrifugo and run tests:

```
docker compose up -d
go test -race -v
docker compose down
```
