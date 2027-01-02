package centrifuge

// Tests for SubscriptionConfig.Since. Those named OnRealServer require the
// docker-compose Centrifugo running on localhost:8000.

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/centrifugal/protocol"
)

// publishNumbers publishes 1..n to the channel and returns the position of the last one.
func publishNumbers(t *testing.T, channel string, n int) StreamPosition {
	t.Helper()
	publisher := newTestJsonClient()
	defer publisher.Close()
	_ = publisher.Connect()
	for i := 1; i <= n; i++ {
		if _, err := publisher.Publish(context.Background(), channel, []byte(strconv.Itoa(i))); err != nil {
			t.Fatalf("publish error: %v", err)
		}
	}
	res, err := publisher.History(context.Background(), channel)
	if err != nil {
		t.Fatalf("history error: %v", err)
	}
	return StreamPosition{Offset: res.Offset, Epoch: res.Epoch}
}

func subscribeSince(t *testing.T, channel string, config SubscriptionConfig) (SubscribedEvent, chan string) {
	t.Helper()
	client := newTestJsonClient()
	t.Cleanup(client.Close)
	_ = client.Connect()
	sub, err := client.NewSubscription(channel, config)
	if err != nil {
		t.Fatalf("new subscription: %v", err)
	}
	subscribed, data := make(chan SubscribedEvent, 1), make(chan string, 16)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
	sub.OnPublication(func(e PublicationEvent) { data <- string(e.Data) })
	_ = sub.Subscribe()
	return waitSubscribed(t, subscribed), data
}

func expectData(t *testing.T, got chan string, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case d := <-got:
			if d != w {
				t.Fatalf("got publication %s, want %s", d, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout waiting for publication %s", w)
		}
	}
	select {
	case d := <-got:
		t.Fatalf("unexpected publication %s", d)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestSinceRecoversFromPositionOnRealServer(t *testing.T) {
	channel := "test_since_" + randString(8)
	top := publishNumbers(t, channel, 5)
	ev, data := subscribeSince(t, channel, SubscriptionConfig{Since: &StreamPosition{Offset: 3, Epoch: top.Epoch}})
	if !ev.WasRecovering || !ev.Recovered {
		t.Fatalf("must recover from the position, got %+v", ev)
	}
	expectData(t, data, "4", "5")
}

func TestSinceZeroPositionGivesWholeHistoryOnRealServer(t *testing.T) {
	channel := "test_since_" + randString(8)
	publishNumbers(t, channel, 3)
	ev, data := subscribeSince(t, channel, SubscriptionConfig{Since: &StreamPosition{}})
	if !ev.WasRecovering || !ev.Recovered {
		t.Fatalf("must recover from the zero position, got %+v", ev)
	}
	expectData(t, data, "1", "2", "3")
}

func TestSinceWithUnknownEpochIsNotRecoveredOnRealServer(t *testing.T) {
	channel := "test_since_" + randString(8)
	publishNumbers(t, channel, 2)
	ev, _ := subscribeSince(t, channel, SubscriptionConfig{Since: &StreamPosition{Offset: 1, Epoch: "gone"}})
	if !ev.WasRecovering || ev.Recovered {
		t.Fatalf("the app must see that recovery failed, got %+v", ev)
	}
}

// fakeSince subscribes to a fake server and returns a wait for its n-th subscribe request.
func fakeSince(t *testing.T, config SubscriptionConfig, result *protocol.SubscribeResult) (*FakeServer, *Subscription, func(n int) *protocol.SubscribeRequest) {
	t.Helper()
	server := NewFakeServer(t)
	requests := make(chan *protocol.SubscribeRequest, 16)
	server.OnSubscribe = func(_ string, req *protocol.SubscribeRequest) *protocol.SubscribeResult {
		requests <- req
		return result
	}
	client := NewProtobufClient(server.URL(), Config{MinReconnectDelay: 10 * time.Millisecond})
	t.Cleanup(client.Close)
	_ = client.Connect()
	sub, err := client.NewSubscription("ch", config)
	if err != nil {
		t.Fatalf("new subscription: %v", err)
	}
	subscribed := make(chan SubscribedEvent, 16)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
	_ = sub.Subscribe()
	return server, sub, func(n int) *protocol.SubscribeRequest {
		t.Helper()
		select {
		case req := <-requests:
			waitSubscribed(t, subscribed)
			return req
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout waiting for subscribe %d", n)
			return nil
		}
	}
}

func expectRecoverFrom(t *testing.T, req *protocol.SubscribeRequest, offset uint64, epoch string) {
	t.Helper()
	if !req.Recover || req.Offset != offset || req.Epoch != epoch {
		t.Fatalf("must recover from %d %q, got recover=%v offset=%d epoch=%q", offset, epoch, req.Recover, req.Offset, req.Epoch)
	}
}

func TestSinceIsOnlyForTheFirstSubscribe(t *testing.T) {
	since := &StreamPosition{Offset: 3, Epoch: "e"}
	server, sub, next := fakeSince(t, SubscriptionConfig{Since: since}, &protocol.SubscribeResult{Recoverable: true, Offset: 7, Epoch: "e"})
	expectRecoverFrom(t, next(1), 3, "e")
	server.CloseConnection()
	expectRecoverFrom(t, next(2), 7, "e")
	if err := sub.Unsubscribe(); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	_ = sub.Subscribe()
	expectRecoverFrom(t, next(3), 7, "e")
	if since.Offset != 3 {
		t.Fatalf("the app's position must not change, got %d", since.Offset)
	}
}

func TestSinceInChannelWithoutRecoveryIsNotAskedAgain(t *testing.T) {
	server, _, next := fakeSince(t, SubscriptionConfig{Since: &StreamPosition{Offset: 3, Epoch: "e"}}, &protocol.SubscribeResult{})
	expectRecoverFrom(t, next(1), 3, "e")
	server.CloseConnection()
	if req := next(2); req.Recover {
		t.Fatalf("the server said there is no recovery, got %+v", req)
	}
}

func TestSinceGoesBeforeGetState(t *testing.T) {
	var calls atomic.Int64
	_, _, next := fakeSince(t, SubscriptionConfig{
		Since: &StreamPosition{Offset: 3, Epoch: "e"},
		GetState: func(SubscriptionGetStateEvent) (StreamPosition, error) {
			calls.Add(1)
			return StreamPosition{Offset: 9, Epoch: "e"}, nil
		},
	}, &protocol.SubscribeResult{Recoverable: true, Offset: 3, Epoch: "e"})
	expectRecoverFrom(t, next(1), 3, "e")
	if calls.Load() != 0 {
		t.Fatalf("GetState must not be called, got %d calls", calls.Load())
	}
}

func TestSinceUnrecoverableCallsGetState(t *testing.T) {
	server := NewFakeServer(t)
	requests := make(chan *protocol.SubscribeRequest, 16)
	server.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Subscribe == nil {
			return nil
		}
		requests <- cmd.Subscribe
		if cmd.Subscribe.Epoch != "now" {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: errorCodeUnrecoverablePosition, Message: "unrecoverable position"}}
		}
		return &protocol.Reply{Id: cmd.Id, Subscribe: &protocol.SubscribeResult{Recoverable: true, Recovered: true, Offset: 9, Epoch: "now"}}
	}
	client := NewProtobufClient(server.URL(), Config{})
	t.Cleanup(client.Close)
	_ = client.Connect()
	sub, err := client.NewSubscription("ch", SubscriptionConfig{
		Since:               &StreamPosition{Offset: 3, Epoch: "gone"},
		MinResubscribeDelay: 10 * time.Millisecond,
		GetState: func(SubscriptionGetStateEvent) (StreamPosition, error) {
			return StreamPosition{Offset: 9, Epoch: "now"}, nil
		},
	})
	if err != nil {
		t.Fatalf("new subscription: %v", err)
	}
	subscribed := make(chan SubscribedEvent, 1)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
	_ = sub.Subscribe()
	waitSubscribed(t, subscribed)
	first := <-requests
	expectRecoverFrom(t, first, 3, "gone")
	if first.Flag&subscriptionFlagRejectUnrecovered == 0 {
		t.Fatalf("without the flag the server doesn't refuse, got flag %d", first.Flag)
	}
	expectRecoverFrom(t, <-requests, 9, "now")
}

// In a channel without recovery the state is loaded once, and the server isn't
// asked to recover again.
func TestGetStateIsNotRepeatedInChannelWithoutRecovery(t *testing.T) {
	var calls atomic.Int64
	server, _, next := fakeSince(t, SubscriptionConfig{
		GetState: func(SubscriptionGetStateEvent) (StreamPosition, error) {
			calls.Add(1)
			return StreamPosition{Offset: 3, Epoch: "e"}, nil
		},
	}, &protocol.SubscribeResult{})
	expectRecoverFrom(t, next(1), 3, "e")
	server.CloseConnection()
	if req := next(2); req.Recover {
		t.Fatalf("the server said there is no recovery, got %+v", req)
	}
	if calls.Load() != 1 {
		t.Fatalf("GetState must be called once, got %d calls", calls.Load())
	}
}

// A reply without recovery clears the recover flag. An invalidation after it must
// not get lost: recovery enabled later would succeed although the state is outdated.
func TestInvalidationInChannelWithoutRecoveryIsKept(t *testing.T) {
	position := StreamPosition{Offset: 3, Epoch: "e"}
	for name, config := range map[string]SubscriptionConfig{
		"Since": {Since: &position},
		"GetState": {GetState: func(SubscriptionGetStateEvent) (StreamPosition, error) {
			return position, nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			result := &protocol.SubscribeResult{}
			server, _, next := fakeSince(t, config, result)
			expectRecoverFrom(t, next(1), 3, "e")
			server.OnSubscribe = nextReplyRecoverable(server.OnSubscribe)
			server.UnsubscribePush("ch", unsubscribedStateInvalidated, "state invalidated")
			if req := next(2); req.Recover {
				t.Fatalf("the server said there is no recovery, got %+v", req)
			}
			server.CloseConnection()
			expectRecoverFrom(t, next(3), 0, stateInvalidatedEpoch)
		})
	}
}

// nextReplyRecoverable answers as a server whose channel got recovery meanwhile,
// and that knows no stream of it.
func nextReplyRecoverable(onSubscribe func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult) func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult {
	return func(channel string, req *protocol.SubscribeRequest) *protocol.SubscribeResult {
		onSubscribe(channel, req)
		return &protocol.SubscribeResult{Recoverable: true}
	}
}
