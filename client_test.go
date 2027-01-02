package centrifuge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/centrifugal/fdelta"
	"github.com/centrifugal/protocol"
	"github.com/gorilla/websocket"
)

type testEventHandler struct {
	onConnected    func(ConnectedEvent)
	onDisconnected func(DisconnectedEvent)
	onError        func(ErrorEvent)
}

func (h *testEventHandler) OnConnected(e ConnectedEvent) {
	if h.onConnected != nil {
		h.onConnected(e)
	}
}

func (h *testEventHandler) OnDisconnected(e DisconnectedEvent) {
	if h.onDisconnected != nil {
		h.onDisconnected(e)
	}
}

func (h *testEventHandler) OnError(e ErrorEvent) {
	if h.onError != nil {
		h.onError(e)
	}
}

type testSubscriptionHandler struct {
	onSubscribe   func(SubscribedEvent)
	onError       func(SubscriptionErrorEvent)
	onPublication func(PublicationEvent)
	onUnsubscribe func(UnsubscribedEvent)
}

func (h *testSubscriptionHandler) OnSubscribe(e SubscribedEvent) {
	if h.onSubscribe != nil {
		h.onSubscribe(e)
	}
}

func (h *testSubscriptionHandler) OnError(e SubscriptionErrorEvent) {
	if h.onError != nil {
		h.onError(e)
	}
}

func (h *testSubscriptionHandler) OnPublication(e PublicationEvent) {
	if h.onPublication != nil {
		h.onPublication(e)
	}
}

func (h *testSubscriptionHandler) OnUnsubscribe(e UnsubscribedEvent) {
	if h.onUnsubscribe != nil {
		h.onUnsubscribe(e)
	}
}

func TestConnectWrongAddress(t *testing.T) {
	client := NewJsonClient("ws://localhost:9000/connection/websocket", Config{})
	defer client.Close()
	doneCh := make(chan error, 1)
	handler := &testEventHandler{
		onError: func(e ErrorEvent) {
			var err TransportError
			if !errors.As(e.Error, &err) {
				doneCh <- fmt.Errorf("wrong error")
				return
			}
			close(doneCh)
		},
	}
	client.OnError(handler.OnError)
	_ = client.Connect()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting moveToDisconnected due to malformed address")
	}
}

func TestSuccessfulConnect(t *testing.T) {
	client := NewProtobufClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	doneCh := make(chan error, 1)
	client.OnConnected(func(e ConnectedEvent) {
		if e.ClientID == "" {
			doneCh <- fmt.Errorf("wrong client ID value")
			return
		}
		close(doneCh)
	})
	client.OnError(func(e ErrorEvent) {
		t.Log(e.Error)
	})
	_ = client.Connect()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting successful connect")
	}
}

func TestDisconnect(t *testing.T) {
	client := NewProtobufClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	connectDoneCh := make(chan error, 1)
	disconnectDoneCh := make(chan error, 1)
	handler := &testEventHandler{
		onConnected: func(e ConnectedEvent) {
			close(connectDoneCh)
		},
		onDisconnected: func(e DisconnectedEvent) {
			close(disconnectDoneCh)
		},
	}
	client.OnConnected(handler.OnConnected)
	client.OnDisconnected(handler.OnDisconnected)
	_ = client.Connect()
	select {
	case err := <-connectDoneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting successful connect")
	}
	_ = client.Disconnect()
	select {
	case err := <-disconnectDoneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting successful moveToDisconnected")
	}
}

func TestPublishProtobuf(t *testing.T) {
	client := NewProtobufClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	_, err := client.Publish(context.Background(), "test", []byte("boom"))
	if err != nil {
		t.Errorf("error publish: %v", err)
	}
}

func TestPublishJSON(t *testing.T) {
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	_, err := client.Publish(context.Background(), "test", []byte("{}"))
	if err != nil {
		t.Errorf("error publish: %v", err)
	}
}

func TestPublishInvalidJSON(t *testing.T) {
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	_, err := client.Publish(context.Background(), "test", []byte("boom"))
	if err == nil {
		t.Errorf("error expected on publish invalid JSON")
	}
}

func TestSubscribeSuccess(t *testing.T) {
	doneCh := make(chan error, 1)
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	sub, err := client.NewSubscription("test")
	if err != nil {
		t.Errorf("error on new subscription: %v", err)
	}
	subHandler := &testSubscriptionHandler{
		onSubscribe: func(e SubscribedEvent) {
			close(doneCh)
		},
	}
	sub.OnSubscribed(subHandler.OnSubscribe)
	_ = sub.Subscribe()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting successful subscribe")
	}
}

func TestSubscribeError(t *testing.T) {
	doneCh := make(chan error, 1)
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	sub, err := client.NewSubscription("test:test")
	if err != nil {
		t.Errorf("error on new subscription: %v", err)
	}
	subHandler := &testSubscriptionHandler{
		onError: func(e SubscriptionErrorEvent) {
			// Due to unknown namespace.
			close(doneCh)
		},
	}
	sub.OnError(subHandler.OnError)
	_ = sub.Subscribe()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting subscribe error")
	}
}

var letterRunes = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")

func randString(n int) string {
	random := rand.New(rand.NewSource(time.Now().UnixNano()))
	b := make([]rune, n)
	for i := range b {
		b[i] = letterRunes[random.Intn(len(letterRunes))]
	}
	return string(b)
}

func TestHandlePublish(t *testing.T) {
	doneCh := make(chan error, 1)
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	sub, err := client.NewSubscription("test_handle_publish")
	if err != nil {
		t.Errorf("error on new subscription: %v", err)
	}
	msg := []byte(`{"unique":"` + randString(6) + strconv.FormatInt(time.Now().UnixNano(), 10) + `"}`)

	publishOkCh := make(chan struct{})

	sub.OnSubscribed(func(e SubscribedEvent) {
		go func() {
			_, err := client.Publish(context.Background(), "test_handle_publish", msg)
			if err != nil {
				t.Fail()
			}
			close(publishOkCh)
		}()
	})
	sub.OnPublication(func(e PublicationEvent) {
		if !bytes.Equal(e.Data, msg) {
			return
		}
		if e.Info == nil {
			doneCh <- fmt.Errorf("expecting non nil publication info")
			return
		}
		close(doneCh)
	})

	_ = sub.Subscribe()

	select {
	case <-publishOkCh:
	case <-time.After(5 * time.Second):
		t.Errorf("expecting publication to be successful")
	}

	select {
	case err := <-doneCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("expecting publication received over subscription")
	}
}

func TestSubscription_Unsubscribe(t *testing.T) {
	subscribedCh := make(chan struct{}, 1)
	unsubscribedCh := make(chan struct{}, 1)
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	sub, err := client.NewSubscription("test_subscription_close")
	if err != nil {
		t.Errorf("error on new subscription: %v", err)
	}
	handler := &testSubscriptionHandler{
		onSubscribe: func(e SubscribedEvent) {
			close(subscribedCh)
		},
		onUnsubscribe: func(event UnsubscribedEvent) {
			close(unsubscribedCh)
		},
	}
	sub.OnUnsubscribed(handler.OnUnsubscribe)
	sub.OnSubscribed(handler.OnSubscribe)
	sub.OnPublication(handler.OnPublication)
	_ = sub.Subscribe()
	select {
	case <-subscribedCh:
		if err != nil {
			t.Errorf("finish with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("timeout waiting for subscribe")
	}
	err = sub.Unsubscribe()
	if err != nil {
		t.Fatal("unexpected error", err)
	}
	select {
	case <-unsubscribedCh:
	case <-time.After(3 * time.Second):
		t.Errorf("timeout waiting for unsubscribe")
	}
}

func TestConcurrentCloseDisconnect(t *testing.T) {
	// Race condition probability between close and disconnect is small,
	// so doing a lot of iterations increase chance of reproducing.
	for i := 0; i < 100; i++ {
		client := NewJsonClient("ws://localhost:8000/connection/websocket", Config{})
		client.OnConnecting(func(ConnectingEvent) {})
		if err := client.Connect(); err != nil {
			t.Fatalf("failed to connect: %v", err)
		}
		sub, err := client.NewSubscription("thechannel", SubscriptionConfig{})
		if err != nil {
			t.Fatalf("failed to subscribe: %v", err)
		}
		sub.OnUnsubscribed(func(UnsubscribedEvent) {})
		sub.OnSubscribing(func(SubscribingEvent) {})
		_ = sub.Subscribe()
		go client.Close()
		client.handleDisconnect(&disconnect{
			Code:      connectingTransportClosed,
			Reason:    "transport closed",
			Reconnect: false,
		})
	}
}

func TestClient_Publish(t *testing.T) {
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	msg := []byte(`{"unique":"` + randString(6) + strconv.FormatInt(time.Now().UnixNano(), 10) + `"}`)
	_, err := client.Publish(context.Background(), "test", msg)
	if err != nil {
		// Publish should be allowed since we are using Centrifugo in insecure mode in tests.
		t.Fatal(err)
	}
}

func TestClient_Presence(t *testing.T) {
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	_, err := client.Presence(context.Background(), "test")
	var e *Error
	if !errors.As(err, &e) {
		t.Fatal("expected protocol error")
	}
	if e.Code != 108 {
		t.Fatal("expected not available error, got " + strconv.FormatUint(uint64(e.Code), 10))
	}
}

func TestClient_PresenceStats(t *testing.T) {
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	_, err := client.PresenceStats(context.Background(), "test")
	var e *Error
	if !errors.As(err, &e) {
		t.Fatal("expected protocol error")
	}
	if e.Code != 108 {
		t.Fatal("expected not available error, got " + strconv.FormatUint(uint64(e.Code), 10))
	}
}

func TestClient_History(t *testing.T) {
	client := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer client.Close()
	_ = client.Connect()
	channel := "test" + randString(10)
	_, err := client.History(
		context.Background(), channel, WithHistoryReverse(false), WithHistoryLimit(100), WithHistorySince(nil))
	if err != nil {
		t.Fatal("got error", err)
	}
}

func TestConcurrentPublishSubscribe(t *testing.T) {
	const (
		numMessages        = 1000
		numResubscritpions = 100
	)

	producer := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer producer.Close()

	if err := producer.Connect(); err != nil {
		t.Fatalf("error on connect: %v", err)
	}

	errChan := make(chan error)
	defer close(errChan)
	go func() {
		for i := 0; i < numMessages; i++ {
			msg := []byte(`{"unique":"` + randString(6) + strconv.FormatInt(time.Now().UnixNano(), 10) + `"}`)
			_, err := producer.Publish(context.Background(), "test_concurrent", msg)
			if err != nil {
				errChan <- fmt.Errorf("error on publish: %v", err)
				return
			}
		}
		errChan <- nil
	}()

	go func() {
		for i := 0; i < numResubscritpions; i++ {
			consumer := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
			if err := consumer.Connect(); err != nil {
				errChan <- fmt.Errorf("error on connect: %v", err)
				return
			}

			handler := &testSubscriptionHandler{}
			sub, err := consumer.NewSubscription("test_concurrent")
			if err != nil {
				errChan <- fmt.Errorf("error on new subscription: %v (%d)", err, i)
				return
			}
			sub.OnSubscribed(handler.OnSubscribe)
			sub.OnPublication(handler.OnPublication)
			if err := sub.Subscribe(); err != nil {
				errChan <- fmt.Errorf("error on subscribe: %v (%d)", err, i)
				return
			}
			sub2, err := consumer.NewSubscription("something_else")
			if err != nil {
				errChan <- fmt.Errorf("error on new subscription: %v (%d)", err, i)
				return
			}
			sub2.OnSubscribed(handler.OnSubscribe)
			sub2.OnPublication(handler.OnPublication)
			if err := sub2.Subscribe(); err != nil {
				errChan <- fmt.Errorf("error on subscribe: %v (%d)", err, i)
				return
			}
		}
		errChan <- nil
	}()

	var err error
	for i := 0; i < 2; i++ {
		if e := <-errChan; e != nil {
			err = e
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentPublishSubscribeDisconnect(t *testing.T) {
	// The purpose of this test is to try to catch possible race conditions
	// that can happen when client is disconnected while receiving messages.
	const (
		numMessages        = 1000
		numResubscritpions = 100
	)

	producer := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
	defer producer.Close()

	if err := producer.Connect(); err != nil {
		t.Fatalf("error on connect: %v", err)
	}

	errChan := make(chan error)
	defer close(errChan)
	go func() {
		for i := 0; i < numMessages; i++ {
			msg := []byte(`{"unique":"` + randString(6) + strconv.FormatInt(time.Now().UnixNano(), 10) + `"}`)
			_, err := producer.Publish(context.Background(), "test_concurrent", msg)
			if err != nil {
				errChan <- fmt.Errorf("error on publish: %v", err)
				return
			}
		}
		errChan <- nil
	}()

	go func() {
		for i := 0; i < numResubscritpions; i++ {
			consumer := NewJsonClient("ws://localhost:8000/connection/websocket?cf_protocol_version=v2", Config{})
			if err := consumer.Connect(); err != nil {
				errChan <- fmt.Errorf("error on connect: %v", err)
				return
			}

			handler := &testSubscriptionHandler{
				onPublication: func(e PublicationEvent) {
					// We just want the callback queue to do its jobs.
					time.Sleep(time.Microsecond)
				},
			}
			sub, err := consumer.NewSubscription("test_concurrent")
			if err != nil {
				errChan <- fmt.Errorf("error on new subscription: %v (%d)", err, i)
				return
			}
			sub.OnSubscribed(handler.OnSubscribe)
			sub.OnPublication(handler.OnPublication)
			if err := sub.Subscribe(); err != nil {
				errChan <- fmt.Errorf("error on subscribe: %v (%d)", err, i)
				return
			}
			sub2, err := consumer.NewSubscription("something_else")
			if err != nil {
				errChan <- fmt.Errorf("error on new subscription: %v (%d)", err, i)
				return
			}
			sub2.OnSubscribed(handler.OnSubscribe)
			sub2.OnPublication(handler.OnPublication)
			if err := sub2.Subscribe(); err != nil {
				errChan <- fmt.Errorf("error on subscribe: %v (%d)", err, i)
				return
			}
			// Simulate random disconnects.
			go func(cl *Client) {
				time.Sleep(time.Duration(rand.Int63n(150)) * time.Millisecond)
				cl.Close()
			}(consumer)
		}
		errChan <- nil
	}()

	var err error
	for i := 0; i < 2; i++ {
		if e := <-errChan; e != nil {
			err = e
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

func testFossil(t *testing.T, client *Client) {
	doneCh := make(chan error, 1)
	channel := "test_handle_publish_fossil" + randString(10)
	sub, err := client.NewSubscription(channel, SubscriptionConfig{
		Delta: DeltaTypeFossil,
	})
	if err != nil {
		t.Errorf("error on new subscription: %v", err)
	}
	msg := []byte(`{"unique":"` + randString(6) + strconv.FormatInt(time.Now().UnixNano(), 10) + `"}`)

	publishOkCh := []chan struct{}{
		make(chan struct{}),
		make(chan struct{}),
	}

	sub.OnSubscribed(func(e SubscribedEvent) {
		if !sub.deltaNegotiated {
			t.Fatal("expecting delta negotiation to be successful")
		}
		go func() {
			for _, ch := range publishOkCh {
				_, err := client.Publish(context.Background(), channel, msg)
				if err != nil {
					t.Fail()
				}
				close(ch)
			}
		}()
	})
	numPublished := 0
	sub.OnPublication(func(e PublicationEvent) {
		if !bytes.Equal(e.Data, msg) {
			return
		}
		numPublished++
		if numPublished == len(publishOkCh) {
			close(doneCh)
		}
	})

	_ = sub.Subscribe()

	for _, ch := range publishOkCh {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("expecting publication to be successful")
		}
	}

	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("finish with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("expecting publication received over subscription")
	}
}

func TestHandlePublishFossil(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		client := NewJsonClient("ws://localhost:8000/connection/websocket", Config{})
		defer client.Close()
		_ = client.Connect()
		testFossil(t, client)
	})

	t.Run("protobuf", func(t *testing.T) {
		client := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
		defer client.Close()
		_ = client.Connect()
		testFossil(t, client)
	})
}

func TestDeltaErrorDisconnectsWithBadProtocol(t *testing.T) {
	brokenDelta := []byte("not a fossil delta")
	for _, tc := range []struct {
		name      string
		recovered bool
		offset    uint64
	}{
		{name: "live publication", offset: 6},
		{name: "recovered publication", recovered: true, offset: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewFakeServer(t)
			s.OnSubscribe = func(ch string, req *protocol.SubscribeRequest) *protocol.SubscribeResult {
				res := &protocol.SubscribeResult{Delta: true, Recoverable: true, Epoch: "e1", Offset: 5}
				if tc.recovered {
					res.WasRecovering = true
					res.Recovered = true
					res.Publications = []*protocol.Publication{{Offset: 5, Data: brokenDelta, Delta: true}}
				}
				return res
			}
			client := NewProtobufClient(s.URL(), Config{})
			defer client.Close()
			errCh := make(chan error, 8)
			client.OnError(func(e ErrorEvent) { errCh <- e.Error })
			disconnectedCh := make(chan DisconnectedEvent, 1)
			client.OnDisconnected(func(e DisconnectedEvent) { disconnectedCh <- e })

			sub, err := client.NewSubscription("news", SubscriptionConfig{Delta: DeltaTypeFossil, Recoverable: true})
			if err != nil {
				t.Fatal(err)
			}
			subscribedCh := make(chan struct{}, 1)
			sub.OnSubscribed(func(SubscribedEvent) { subscribedCh <- struct{}{} })
			publicationCh := make(chan PublicationEvent, 1)
			sub.OnPublication(func(e PublicationEvent) { publicationCh <- e })
			_ = sub.Subscribe()
			_ = client.Connect()

			if !tc.recovered {
				select {
				case <-subscribedCh:
				case <-time.After(3 * time.Second):
					t.Fatal("timeout waiting for subscribed")
				}
				s.SendPush(&protocol.Push{Channel: "news", Pub: &protocol.Publication{Offset: tc.offset, Data: brokenDelta, Delta: true}})
			}

			deadline := time.After(3 * time.Second)
			for found := false; !found; {
				select {
				case err := <-errCh:
					var deltaErr DeltaError
					if errors.As(err, &deltaErr) {
						if deltaErr.Channel != "news" || deltaErr.Offset != tc.offset {
							t.Fatalf("unexpected delta error: %v", deltaErr)
						}
						found = true
					}
				case <-deadline:
					t.Fatal("timeout waiting for DeltaError")
				}
			}
			select {
			case e := <-disconnectedCh:
				if e.Code != disconnectBadProtocol {
					t.Fatalf("expected disconnect code %d, got %d", disconnectBadProtocol, e.Code)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timeout waiting for disconnected")
			}
			select {
			case e := <-publicationCh:
				t.Fatalf("publication with a broken delta delivered: %v", e)
			case <-subscribedCh:
				if tc.recovered {
					t.Fatal("subscribed emitted for a subscribe reply with a broken delta")
				}
			case <-time.After(300 * time.Millisecond):
			}
			if state := client.State(); state != StateDisconnected {
				t.Fatalf("expected client to stay disconnected, got %s", state)
			}
			connects := 0
			for _, cmd := range s.Received() {
				if cmd.Connect != nil {
					connects++
				}
			}
			if connects != 1 {
				t.Fatalf("expected no reconnect, got %d connect commands", connects)
			}
		})
	}
}

func TestApplyDeltaErrorsReturned(t *testing.T) {
	jsonClient := NewJsonClient("ws://localhost:8000/connection/websocket", Config{})
	defer jsonClient.Close()
	protobufClient := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
	defer protobufClient.Close()
	for _, tc := range []struct {
		name   string
		client *Client
		pub    *protocol.Publication
	}{
		// With delta negotiated over JSON, publication data must be a JSON string.
		{name: "json delta not a string", client: jsonClient, pub: &protocol.Publication{Data: []byte(`{"not":"a string"}`), Delta: true}},
		{name: "json data not a string", client: jsonClient, pub: &protocol.Publication{Data: []byte(`{"not":"a string"}`)}},
		{name: "copy without base", client: protobufClient, pub: &protocol.Publication{Data: []byte("3\n3@0,"), Delta: true}},
		// An insert whose length runs past the end of the delta. The previous
		// library sliced past the end and panicked here; fdelta rejects it.
		{name: "insert past end of delta", client: protobufClient, pub: &protocol.Publication{Data: []byte("3\n3:a"), Delta: true}},
		// A valid insert-only delta still needs a base: the server never sends
		// a delta before the full publication it is based on.
		{name: "insert without base", client: protobufClient, pub: &protocol.Publication{Data: fdelta.Create(nil, []byte("test")), Delta: true}},
		{name: "json insert without base", client: jsonClient, pub: &protocol.Publication{Data: []byte(strconv.Quote(string(fdelta.Create(nil, []byte("test"))))), Delta: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub, err := tc.client.NewSubscription(tc.name, SubscriptionConfig{Delta: DeltaTypeFossil})
			if err != nil {
				t.Fatal(err)
			}
			sub.deltaNegotiated = true
			if _, err := sub.applyDeltaLocked(tc.pub, PublicationEvent{}); err == nil {
				t.Fatalf("expected an error for publication %v", tc.pub)
			}
		})
	}
}

// holdFirstSubscribe makes s wait with its reply to the first subscribe command
// until release is called, like a server under latency: later commands on the
// connection wait behind it, in order. release also runs when the test ends.
func holdFirstSubscribe(t *testing.T, s *FakeServer) (received chan struct{}, release func()) {
	received = make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce, holdOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Subscribe != nil {
			held := false
			holdOnce.Do(func() { held = true })
			if held {
				close(received)
				<-releaseCh
			}
		}
		return nil
	}
	return received, release
}

// subscriptionCommands lists the subscribe and unsubscribe commands the server
// received for channel, in order.
func subscriptionCommands(s *FakeServer, channel string) []string {
	var commands []string
	for _, cmd := range s.Received() {
		switch {
		case cmd.Subscribe != nil && cmd.Subscribe.Channel == channel:
			commands = append(commands, "subscribe")
		case cmd.Unsubscribe != nil && cmd.Unsubscribe.Channel == channel:
			commands = append(commands, "unsubscribe")
		}
	}
	return commands
}

// Removing a Subscription that was already removed must not remove a newer
// Subscription to the same channel from the registry: the newer one would then
// not be resubscribed after a reconnect.
func TestRemoveSubscriptionKeepsNewerSubscriptionToSameChannel(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{})
	defer client.Close()

	sub1, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveSubscription(sub1); err != nil {
		t.Fatal(err)
	}
	sub2, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveSubscription(sub1); err != nil {
		t.Fatal(err)
	}
	if sub, ok := client.GetSubscription("news"); !ok || sub != sub2 {
		t.Fatal("removing the stale subscription removed the newer subscription to the same channel")
	}
}

// A reply without the result its callback reads, which only a non-conforming
// server or proxy sends, panicked the reader goroutine and exited the process.
// It must end the connection like a frame that can't be decoded, fail the call
// and reconnect.
func TestMalformedReplyReconnects(t *testing.T) {
	getToken := func(ConnectionTokenEvent) (string, error) { return "token", nil }
	call := func(fn func() error) chan error {
		errCh := make(chan error, 1)
		go func() { errCh <- fn() }()
		return errCh
	}
	tests := []struct {
		name    string
		config  Config
		setup   func(s *FakeServer)
		matches func(cmd *protocol.Command) bool
		// act sends the command once connected and returns the call's result,
		// nil when the command isn't sent by a call.
		act func(client *Client) chan error
	}{
		{
			name:    "connect",
			matches: func(cmd *protocol.Command) bool { return cmd.Connect != nil },
		},
		{
			name:    "subscribe",
			matches: func(cmd *protocol.Command) bool { return cmd.Subscribe != nil },
			act: func(client *Client) chan error {
				sub, _ := client.NewSubscription("ch")
				_ = sub.Subscribe()
				return nil
			},
		},
		{
			name:   "refresh",
			config: Config{GetToken: getToken},
			setup: func(s *FakeServer) {
				s.ConnectResult = &protocol.ConnectResult{Client: "c", Ping: 25, Expires: true, Ttl: 1}
			},
			matches: func(cmd *protocol.Command) bool { return cmd.Refresh != nil },
			// Sent by the client itself when the ttl ends.
			act: func(*Client) chan error { return nil },
		},
		{
			name: "sub_refresh",
			setup: func(s *FakeServer) {
				s.OnSubscribe = func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult {
					return &protocol.SubscribeResult{Expires: true, Ttl: 1}
				}
			},
			matches: func(cmd *protocol.Command) bool { return cmd.SubRefresh != nil },
			act: func(client *Client) chan error {
				sub, _ := client.NewSubscription("ch", SubscriptionConfig{
					GetToken: func(SubscriptionTokenEvent) (string, error) { return "token", nil },
				})
				_ = sub.Subscribe()
				return nil
			},
		},
		{
			name:    "rpc",
			matches: func(cmd *protocol.Command) bool { return cmd.Rpc != nil },
			act: func(client *Client) chan error {
				return call(func() error { _, err := client.RPC(context.Background(), "method", nil); return err })
			},
		},
		{
			name:    "history",
			matches: func(cmd *protocol.Command) bool { return cmd.History != nil },
			act: func(client *Client) chan error {
				return call(func() error { _, err := client.History(context.Background(), "ch"); return err })
			},
		},
		{
			name:    "presence",
			matches: func(cmd *protocol.Command) bool { return cmd.Presence != nil },
			act: func(client *Client) chan error {
				return call(func() error { _, err := client.Presence(context.Background(), "ch"); return err })
			},
		},
		{
			name:    "presence_stats",
			matches: func(cmd *protocol.Command) bool { return cmd.PresenceStats != nil },
			act: func(client *Client) chan error {
				return call(func() error { _, err := client.PresenceStats(context.Background(), "ch"); return err })
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewFakeServer(t)
			if tt.setup != nil {
				tt.setup(s)
			}
			var once atomic.Bool
			s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
				if tt.matches(cmd) && once.CompareAndSwap(false, true) {
					return &protocol.Reply{Id: cmd.Id}
				}
				return nil
			}
			client := NewProtobufClient(s.URL(), tt.config)
			defer client.Close()
			connected, checkReconnected := expectReconnect(t, client, tt.act != nil)

			_ = client.Connect()
			var callErr chan error
			if tt.act != nil {
				waitCh(t, connected, "connected")
				callErr = tt.act(client)
			}
			checkReconnected()
			if callErr != nil {
				if err := waitCh(t, callErr, "call result"); !errors.Is(err, ErrClientDisconnected) {
					t.Fatalf("expected ErrClientDisconnected, got %v", err)
				}
			}
		})
	}
}

// expectReconnect watches a client whose connection gets something it can't
// understand: check, called after that, expects the client to connect again and
// never to be disconnected. wasConnected says that it happens on an established
// connection, which is reported as a closed transport.
func expectReconnect(t *testing.T, client *Client, wasConnected bool) (connected chan struct{}, check func()) {
	t.Helper()
	connected = make(chan struct{}, 16)
	connecting := make(chan ConnectingEvent, 16)
	disconnected := make(chan DisconnectedEvent, 1)
	client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
	client.OnConnecting(func(e ConnectingEvent) { connecting <- e })
	client.OnDisconnected(func(e DisconnectedEvent) {
		select {
		case disconnected <- e:
		default:
		}
	})
	return connected, func() {
		t.Helper()
		select {
		case <-connected:
		case e := <-disconnected:
			t.Fatalf("expected a reconnect, got disconnected with code %d (%s)", e.Code, e.Reason)
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for the reconnect")
		}
		if e := waitCh(t, connecting, "connecting"); e.Code != connectingConnectCalled {
			t.Fatalf("expected connecting code %d, got %d (%s)", connectingConnectCalled, e.Code, e.Reason)
		}
		if wasConnected {
			if e := waitCh(t, connecting, "connecting"); e.Code != connectingTransportClosed {
				t.Fatalf("expected connecting code %d, got %d (%s)", connectingTransportClosed, e.Code, e.Reason)
			}
		}
	}
}

// Data that can't be decoded, usually the login page of a public network, ended
// the client permanently.
func TestUndecodableDataReconnects(t *testing.T) {
	const page = "<html>Please log in</html>"
	t.Run("instead_of_connect_reply", func(t *testing.T) {
		var once atomic.Bool
		client := NewJsonClient(newJSONReplyServer(t, func(cmd *protocol.Command) string {
			if once.CompareAndSwap(false, true) {
				return page
			}
			return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25}}`, cmd.Id)
		}), Config{})
		defer client.Close()
		_, checkReconnected := expectReconnect(t, client, false)
		_ = client.Connect()
		checkReconnected()
	})
	t.Run("on_established_connection", func(t *testing.T) {
		var once atomic.Bool
		client := NewJsonClient(newJSONReplyServer(t, func(cmd *protocol.Command) string {
			switch {
			case cmd.Connect != nil:
				return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25}}`, cmd.Id)
			case once.CompareAndSwap(false, true):
				// What follows on the same connection must not be handled.
				return page + "\n" + `{"push":{"message":{"data":{}}}}`
			}
			return fmt.Sprintf(`{"id":%d,"subscribe":{}}`, cmd.Id)
		}), Config{})
		defer client.Close()
		messages := make(chan struct{}, 1)
		client.OnMessage(func(MessageEvent) { messages <- struct{}{} })
		connected, checkReconnected := expectReconnect(t, client, true)
		_ = client.Connect()
		waitCh(t, connected, "connected")
		sub, err := client.NewSubscription("ch")
		if err != nil {
			t.Fatal(err)
		}
		subscribed := make(chan SubscribedEvent, 1)
		sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
		_ = sub.Subscribe()
		checkReconnected()
		waitCh(t, subscribed, "subscribed")
		select {
		case <-messages:
			t.Fatal("a message after undecodable data was delivered")
		default:
		}
	})
}

// Each attempt that gets something undecodable is reported: the client stays in
// connecting, so nothing else tells the application why.
func TestUndecodableConnectReplyIsReported(t *testing.T) {
	for name, reply := range map[string]string{
		"login_page": "<html>Please log in</html>",
		"no_result":  `{"id":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			var once atomic.Bool
			client := NewJsonClient(newJSONReplyServer(t, func(cmd *protocol.Command) string {
				if once.CompareAndSwap(false, true) {
					return reply
				}
				return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25}}`, cmd.Id)
			}), Config{})
			defer client.Close()
			errs := make(chan error, 16)
			client.OnError(func(e ErrorEvent) { errs <- e.Error })
			_, checkReconnected := expectReconnect(t, client, false)
			_ = client.Connect()
			checkReconnected()
			var transportErr TransportError
			if err := waitCh(t, errs, "error"); !errors.As(err, &transportErr) {
				t.Fatalf("expected TransportError, got %v", err)
			}
			select {
			case err := <-errs:
				t.Fatalf("one failed attempt reported twice: %v", err)
			default:
			}
		})
	}
}

// A call that gets a malformed reply fails at once, like all others when the
// connection ends, not after the event handlers ran: a handler may need a lock
// that the caller holds.
func TestMalformedReplyFailsCallBeforeHandlers(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Rpc != nil {
			return &protocol.Reply{Id: cmd.Id}
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{})
	defer client.Close()
	connected := make(chan struct{}, 16)
	client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
	callReturned := make(chan struct{})
	client.OnConnecting(func(e ConnectingEvent) {
		if e.Code == connectingTransportClosed {
			<-callReturned
		}
	})
	_ = client.Connect()
	waitCh(t, connected, "connected")

	result := make(chan error, 1)
	go func() {
		_, err := client.RPC(context.Background(), "method", nil)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ErrClientDisconnected) {
			t.Errorf("expected ErrClientDisconnected, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("the call waits for the event handler")
	}
	close(callReturned)
	waitCh(t, connected, "connected again")
}

// newJSONReplyServer starts a WebSocket server speaking the JSON protocol that
// answers each command with the reply returned for it. The protobuf FakeServer
// can't send a null publication or server-side subscription.
func newJSONReplyServer(t *testing.T, reply func(cmd *protocol.Command) string) string {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			decoder := protocol.NewJSONCommandDecoder(data)
			for {
				// The last command in a frame comes together with io.EOF.
				cmd, err := decoder.Decode()
				if cmd != nil && cmd.Id != 0 {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(reply(cmd))); err != nil {
						return
					}
				}
				if err != nil {
					break
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// A faulty server can send undecodable data after every connect: the delay must
// grow, though each connect succeeds, and each time is reported. With a
// subscription the client writes while the transport closes itself, and the failed
// write must not hide the reason.
func TestUndecodableDataAfterEveryConnect(t *testing.T) {
	const result = `{"id":%d,"connect":{"client":"c","ping":25,"session":"s","node":"n"}}` + "\n<html>\n"
	websocket := newJSONReplyServer(t, func(cmd *protocol.Command) string {
		return fmt.Sprintf(result, cmd.Id)
	})
	stream := newFakeStreamServer(t)
	stream.onStream = func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = fmt.Fprintf(w, result, 1)
		return true
	}
	for name, url := range map[string]string{"websocket": websocket, "http_stream": stream.streamURL()} {
		for _, subs := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s_%d_subs", name, subs), func(t *testing.T) {
				client := NewJsonClient(url, Config{})
				defer client.Close()
				strategy := &recordedAttempts{attempts: make(chan int, 1000)}
				client.reconnectStrategy = strategy
				errs := make(chan error, 1000)
				client.OnError(func(e ErrorEvent) { errs <- e.Error })
				if subs > 0 {
					sub, err := client.NewSubscription("ch")
					if err != nil {
						t.Fatal(err)
					}
					_ = sub.Subscribe()
				}
				_ = client.Connect()
				for i := 1; i <= 8; i++ {
					if n := waitCh(t, strategy.attempts, "reconnect"); n != i {
						t.Fatalf("delay of attempt %d, expected %d", n, i)
					}
					var transportErr TransportError
					if err := waitCh(t, errs, "error"); !errors.As(err, &transportErr) {
						t.Fatalf("expected TransportError, got %v", err)
					}
				}
				_ = client.Disconnect()
				_ = client.Connect()
				for n := range strategy.attempts {
					if n == 1 {
						break // The app's Connect starts from the minimum again.
					}
					if n > 100 {
						t.Fatal("the delay didn't start again after Connect")
					}
				}
			})
		}
	}
}

// OnError may take longer than the timeout of the connect: the failure is still
// reported once.
func TestFailedConnectReportedOnceWithSlowHandler(t *testing.T) {
	for name, reply := range map[string]string{"undecodable": "<html>", "malformed": `{"id":1}`} {
		t.Run(name, func(t *testing.T) {
			var once atomic.Bool
			client := NewJsonClient(newJSONReplyServer(t, func(cmd *protocol.Command) string {
				if once.CompareAndSwap(false, true) {
					return reply
				}
				return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25}}`, cmd.Id)
			}), Config{ReadTimeout: 50 * time.Millisecond})
			defer client.Close()
			var errs atomic.Int32
			client.OnError(func(ErrorEvent) {
				errs.Add(1)
				time.Sleep(150 * time.Millisecond)
			})
			connected := make(chan struct{}, 1)
			client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
			_ = client.Connect()
			waitCh(t, connected, "connected")
			if n := errs.Load(); n != 1 {
				t.Fatalf("%d errors reported, expected 1", n)
			}
		})
	}
}

// The server closes with a code that means stop while the application sends: the
// failed write must not turn it into a reconnect.
func TestStopWhileWriting(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":1,"connect":{"client":"c","ping":25}}`+"\n"+`{"push":{"message":{"data":1}}}`))
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(3500, "stop"), time.Now().Add(time.Second))
		_, _, _ = conn.ReadMessage()
		_, _, _ = conn.ReadMessage()
	}))
	defer srv.Close()
	client := NewJsonClient("ws"+strings.TrimPrefix(srv.URL, "http"), Config{MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
	defer client.Close()
	client.OnMessage(func(MessageEvent) {
		time.Sleep(50 * time.Millisecond) // The close has arrived by then.
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			_ = client.Send(context.Background(), []byte("1"))
		}()
		<-sent
		time.Sleep(20 * time.Millisecond)
	})
	disconnected := make(chan DisconnectedEvent, 4)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	_ = client.Connect()
	if e := waitCh(t, disconnected, "disconnected"); e.Code != 3500 {
		t.Fatalf("unexpected event %+v", e)
	}
}

func TestBadDataDelayStartsAgain(t *testing.T) {
	client := NewJsonClient("ws://localhost:1", Config{MaxReconnectDelay: time.Second})
	defer client.Close()
	bad := badData("decode error", errors.New("e"))
	for i, step := range []struct {
		d      *disconnect
		lasted time.Duration
		want   int
	}{
		{bad, 0, 0}, {bad, 0, 1}, {bad, 0, 2},
		{&disconnect{Reconnect: true}, 0, 0}, {bad, 0, 0}, {bad, 0, 1},
		{bad, 2 * time.Second, 0}, {bad, 0, 1},
	} {
		client.reconnectAttempts = 0
		client.connectedAt = time.Now().Add(-step.lasted)
		client.countBadDataLocked(step.d)
		if n := client.reconnectAttempts; n != step.want {
			t.Fatalf("step %d: %d attempts counted, expected %d", i, n, step.want)
		}
	}
}

type recordedAttempts struct{ attempts chan int }

func (r *recordedAttempts) timeBeforeNextAttempt(attempt int) time.Duration {
	r.attempts <- attempt
	return time.Millisecond
}

// A null publication or server-side subscription in a JSON reply panicked the
// reader goroutine: for a recovered publication in the connect reply even
// without a server-side publication handler, since offsets advance without one.
func TestJSONReplyWithNullElementsReconnects(t *testing.T) {
	connectReply := func(cmd *protocol.Command) string {
		return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25}}`, cmd.Id)
	}
	tests := []struct {
		name  string
		reply func(cmd *protocol.Command) string
		act   func(client *Client)
	}{
		{
			name: "connect_recovered_publication",
			reply: func(cmd *protocol.Command) string {
				return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25,"subs":{"ss":{"recoverable":true,"publications":[null]}}}}`, cmd.Id)
			},
		},
		{
			name: "connect_server_side_subscription",
			reply: func(cmd *protocol.Command) string {
				return fmt.Sprintf(`{"id":%d,"connect":{"client":"c","ping":25,"subs":{"ss":null}}}`, cmd.Id)
			},
		},
		{
			name: "subscribe_publication",
			reply: func(cmd *protocol.Command) string {
				if cmd.Subscribe != nil {
					return fmt.Sprintf(`{"id":%d,"subscribe":{"recoverable":true,"epoch":"e","publications":[null]}}`, cmd.Id)
				}
				return connectReply(cmd)
			},
			act: func(client *Client) {
				sub, _ := client.NewSubscription("ch")
				_ = sub.Subscribe()
			},
		},
		{
			name: "history_publication",
			reply: func(cmd *protocol.Command) string {
				if cmd.History != nil {
					return fmt.Sprintf(`{"id":%d,"history":{"publications":[null]}}`, cmd.Id)
				}
				return connectReply(cmd)
			},
			act: func(client *Client) {
				go func() { _, _ = client.History(context.Background(), "ch") }()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var once atomic.Bool
			client := NewJsonClient(newJSONReplyServer(t, func(cmd *protocol.Command) string {
				reply := tt.reply(cmd)
				if strings.Contains(reply, "null") && !once.CompareAndSwap(false, true) {
					if cmd.Connect != nil {
						return connectReply(cmd)
					}
					return fmt.Sprintf(`{"id":%d,"subscribe":{}}`, cmd.Id)
				}
				return reply
			}), Config{})
			defer client.Close()
			connected, checkReconnected := expectReconnect(t, client, tt.act != nil)

			_ = client.Connect()
			if tt.act != nil {
				waitCh(t, connected, "connected")
				tt.act(client)
			}
			checkReconnected()
		})
	}
}

// A join without client info, which only a non-conforming server sends,
// panicked the reader goroutine in the join handler.
func TestJoinWithoutInfoIsDelivered(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("ch", SubscriptionConfig{JoinLeave: true})
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan SubscribedEvent, 1)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
	joins := make(chan JoinEvent, 1)
	sub.OnJoin(func(e JoinEvent) { joins <- e })
	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed")

	s.SendPush(&protocol.Push{Channel: "ch", Join: &protocol.Join{}})
	if e := waitCh(t, joins, "join"); e.Client != "" {
		t.Fatalf("expected an empty client info, got %+v", e.ClientInfo)
	}
	if state := client.State(); state != StateConnected {
		t.Fatalf("expected connected, got %s", state)
	}
}

// A publication marked as a delta on a subscription without negotiated delta
// was delivered with the delta bytes as its data. It must be reported like a
// delta that can't be applied.
func TestDeltaPublicationWithoutNegotiatedDeltaIsReported(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{})
	errs := make(chan error, 4)
	client.OnError(func(e ErrorEvent) {
		select {
		case errs <- e.Error:
		default:
		}
	})
	disconnected := make(chan DisconnectedEvent, 4)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	sub, err := client.NewSubscription("ch")
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan SubscribedEvent, 1)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribed <- e })
	publications := make(chan PublicationEvent, 1)
	sub.OnPublication(func(e PublicationEvent) { publications <- e })
	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed")

	s.SendPush(&protocol.Push{Channel: "ch", Pub: &protocol.Publication{Data: []byte("delta"), Delta: true, Offset: 1}})
	var deltaErr DeltaError
	if err := waitCh(t, errs, "error"); !errors.As(err, &deltaErr) {
		t.Fatalf("expected DeltaError, got %v", err)
	}
	if e := waitCh(t, disconnected, "disconnect"); e.Code != disconnectBadProtocol {
		t.Fatalf("expected disconnect code %d, got %d (%s)", disconnectBadProtocol, e.Code, e.Reason)
	}
	select {
	case e := <-publications:
		t.Fatalf("delta data delivered as a publication: %q", e.Data)
	default:
	}
}

// A connection refresh reply with ttl 0 made the client refresh in a loop.
func TestConnectionRefreshWithZeroTTLDoesNotLoop(t *testing.T) {
	s := NewFakeServer(t)
	s.ConnectResult = &protocol.ConnectResult{Client: "c", Ping: 25, Expires: true, Ttl: 0}
	var refreshes atomic.Int32
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Refresh == nil {
			return nil
		}
		refreshes.Add(1)
		return &protocol.Reply{Id: cmd.Id, Refresh: &protocol.RefreshResult{Expires: true, Ttl: 0}}
	}
	client := NewProtobufClient(s.URL(), Config{
		Token:    "token",
		GetToken: func(ConnectionTokenEvent) (string, error) { return "token", nil },
	})
	defer client.Close()
	_ = client.Connect()
	time.Sleep(1500 * time.Millisecond)
	if n := refreshes.Load(); n > 2 {
		t.Fatalf("expected at most 2 refreshes in 1.5s, got %d", n)
	}
}

// The command id wrapped around to 0 after 2^32 commands. A server closes the
// connection on a command with id 0, so a long-lived client ended disconnected.
func TestCommandIDSkipsZeroOnWraparound(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{ReadTimeout: 500 * time.Millisecond})
	atomic.StoreUint32(&client.cmdID, math.MaxUint32)
	if _, err := client.Publish(context.Background(), "ch", []byte(`{}`)); err != nil {
		t.Fatalf("publish after the command id wrapped around: %v", err)
	}
	received := s.Received()
	if id := received[len(received)-1].Id; id == 0 {
		t.Fatal("command sent with id 0")
	}
}

// Subscribe() on a Subscription removed from the client returned nil and the
// subscription reported subscribed, but it received no publications and wasn't
// resubscribed after a reconnect: both go through the client's registry.
func TestSubscribeRemovedSubscriptionFails(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveSubscription(sub); err != nil {
		t.Fatal(err)
	}
	if err := sub.Subscribe(); err == nil {
		t.Fatalf("expected an error subscribing a removed subscription, got nil and state %s", sub.State())
	}
	if state := sub.State(); state != SubStateUnsubscribed {
		t.Fatalf("expected unsubscribed, got %s", state)
	}
	time.Sleep(100 * time.Millisecond)
	for _, cmd := range s.Received() {
		if cmd.Subscribe != nil {
			t.Fatal("subscribe sent for a removed subscription")
		}
	}
}

// A call whose write failed, e.g. racing a transport failure, returned io.EOF,
// which isn't one of the errors a call documents.
func TestFailedWriteReturnsErrClientDisconnected(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{})
	client.transportMu.RLock()
	tr := client.transport
	client.transportMu.RUnlock()
	_ = tr.Close()
	cmd := &protocol.Command{Id: client.nextCmdID(), Publish: &protocol.PublishRequest{Channel: "ch", Data: []byte(`{}`)}}
	if err := client.sendOn(tr, cmd); !errors.Is(err, ErrClientDisconnected) {
		t.Fatalf("expected ErrClientDisconnected, got %v", err)
	}
}

func connectFakeClient(t *testing.T, s *FakeServer, config Config) *Client {
	t.Helper()
	client := NewProtobufClient(s.URL(), config)
	t.Cleanup(client.Close)
	connectedCh := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connectedCh <- struct{}{}:
		default:
		}
	})
	_ = client.Connect()
	waitCh(t, connectedCh, "connected")
	return client
}

func TestSubscribeAfterUnsubscribeWithSubscribePending(t *testing.T) {
	s := NewFakeServer(t)
	subscribeReceived, releaseSubscribe := holdFirstSubscribe(t, s)
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	subscribedCh := make(chan struct{}, 4)
	sub.OnSubscribed(func(SubscribedEvent) { subscribedCh <- struct{}{} })

	_ = sub.Subscribe()
	waitCh(t, subscribeReceived, "subscribe command")
	_ = sub.Unsubscribe()
	_ = sub.Subscribe()
	releaseSubscribe()
	waitCh(t, subscribedCh, "subscribed")
	time.Sleep(200 * time.Millisecond)

	commands := subscriptionCommands(s, "news")
	if len(commands) == 0 || commands[len(commands)-1] != "subscribe" {
		t.Fatalf("client subscribed, but the server received %v: it has no subscription", commands)
	}
	if state := sub.State(); state != SubStateSubscribed {
		t.Fatalf("expected subscribed, got %s", state)
	}
}

// The server's unsubscribe can arrive when the application has already called
// Unsubscribe and Subscribe: it's about the earlier subscription, and the last call
// wins.
func TestLateServerUnsubscribeIgnored(t *testing.T) {
	for _, code := range []uint32{2000, 2500} {
		t.Run(strconv.Itoa(int(code)), func(t *testing.T) {
			s := NewFakeServer(t)
			subscribeReceived, releaseSubscribe := holdFirstSubscribe(t, s)
			client := connectFakeClient(t, s, Config{})
			sub, err := client.NewSubscription("news")
			if err != nil {
				t.Fatal(err)
			}
			message := make(chan struct{}, 1)
			client.OnMessage(func(MessageEvent) { message <- struct{}{} })
			subscribed := make(chan struct{}, 2)
			sub.OnSubscribed(func(SubscribedEvent) { subscribed <- struct{}{} })
			sub.OnUnsubscribed(func(e UnsubscribedEvent) {
				if e.Code != unsubscribedClientClosed {
					t.Errorf("unexpected event %+v", e)
				}
			})
			var subscribing atomic.Int32
			sub.OnSubscribing(func(SubscribingEvent) { subscribing.Add(1) })

			_ = sub.Subscribe()
			waitCh(t, subscribeReceived, "subscribe command")
			s.UnsubscribePush("news", code, "by server")
			s.SendPush(&protocol.Push{Message: &protocol.Message{Data: []byte("1")}})
			waitCh(t, message, "message after the unsubscribe")
			releaseSubscribe()
			waitCh(t, subscribed, "subscribed")

			if commands := subscriptionCommands(s, "news"); len(commands) != 1 {
				t.Fatalf("the server received %v, expected one subscribe", commands)
			}
			if n := subscribing.Load(); n != 1 {
				t.Fatalf("%d subscribing events, expected 1", n)
			}
		})
	}
}

func TestJoinLeaveNotEmittedWhenNotSubscribed(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("news", SubscriptionConfig{JoinLeave: true})
	if err != nil {
		t.Fatal(err)
	}
	subscribedCh := make(chan struct{}, 1)
	sub.OnSubscribed(func(SubscribedEvent) { subscribedCh <- struct{}{} })
	joinCh := make(chan JoinEvent, 4)
	sub.OnJoin(func(e JoinEvent) { joinCh <- e })
	leaveCh := make(chan LeaveEvent, 4)
	sub.OnLeave(func(e LeaveEvent) { leaveCh <- e })
	join := &protocol.Push{Channel: "news", Join: &protocol.Join{Info: &protocol.ClientInfo{Client: "other"}}}
	leave := &protocol.Push{Channel: "news", Leave: &protocol.Leave{Info: &protocol.ClientInfo{Client: "other"}}}

	_ = sub.Subscribe()
	waitCh(t, subscribedCh, "subscribed")
	s.SendPush(join)
	waitCh(t, joinCh, "join while subscribed")

	_ = sub.Unsubscribe()
	s.SendPush(join)
	s.SendPush(leave)
	time.Sleep(200 * time.Millisecond)
	select {
	case <-joinCh:
		t.Fatal("join emitted after unsubscribe")
	case <-leaveCh:
		t.Fatal("leave emitted after unsubscribe")
	default:
	}
}

func TestSubscriptionCallFailsWhenUnsubscribedWhileSubscribing(t *testing.T) {
	s := NewFakeServer(t)
	subscribeReceived, _ := holdFirstSubscribe(t, s)
	client := connectFakeClient(t, s, Config{ReadTimeout: 3 * time.Second})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	_ = sub.Subscribe()
	waitCh(t, subscribeReceived, "subscribe command")

	resultCh := make(chan error, 1)
	go func() {
		_, err := sub.Publish(context.Background(), []byte(`{}`))
		resultCh <- err
	}()
	// Let Publish wait for the subscription.
	time.Sleep(50 * time.Millisecond)
	_ = sub.Unsubscribe()
	select {
	case err := <-resultCh:
		if !errors.Is(err, ErrSubscriptionUnsubscribed) {
			t.Fatalf("expected ErrSubscriptionUnsubscribed, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Publish still waiting 1s after Unsubscribe()")
	}
}

// Client calls from event handlers, and Close with handlers still queued.
// Handlers run on the callback queue's goroutine, so a call made there must not
// wait for the queue.

// returnsWithin reports whether fn returns within d.
func returnsWithin(d time.Duration, fn func()) bool {
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

func TestConnectFromDisconnectedHandler(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	closeOnCleanup(t, client)
	client.OnConnecting(func(ConnectingEvent) {})
	connectedCh := make(chan struct{}, 4)
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })
	handlerReturned := make(chan struct{}, 1)
	var once sync.Once
	client.OnDisconnected(func(DisconnectedEvent) {
		once.Do(func() {
			_ = client.Connect()
			handlerReturned <- struct{}{}
		})
	})
	_ = client.Connect()
	waitCh(t, connectedCh, "connected")

	s.DisconnectPush(3500, "terminal disconnect")
	select {
	case <-handlerReturned:
	case <-time.After(time.Second):
		t.Fatal("Connect() called from OnDisconnected with OnConnecting set never returned")
	}
	waitCh(t, connectedCh, "connected again")
}

func TestConnectFromHandlerWithDialErrorReported(t *testing.T) {
	s := NewFakeServer(t)
	var failDial atomic.Bool
	client := NewProtobufClient(s.URL(), Config{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if failDial.Load() {
				return nil, errors.New("dial refused")
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		MinReconnectDelay: time.Second,
	})
	closeOnCleanup(t, client)
	errorCh := make(chan error, 8)
	client.OnError(func(e ErrorEvent) {
		select {
		case errorCh <- e.Error:
		default:
		}
	})
	connectedCh := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })
	handlerReturned := make(chan struct{}, 1)
	var once sync.Once
	client.OnDisconnected(func(DisconnectedEvent) {
		once.Do(func() {
			failDial.Store(true)
			_ = client.Connect()
			handlerReturned <- struct{}{}
		})
	})
	_ = client.Connect()
	waitCh(t, connectedCh, "connected")

	s.DisconnectPush(3500, "terminal disconnect")
	select {
	case <-handlerReturned:
	case <-time.After(time.Second):
		t.Fatal("Connect() called from OnDisconnected with a failing dial and OnError set never returned")
	}
	var transportErr TransportError
	if err := waitCh(t, errorCh, "dial error"); !errors.As(err, &transportErr) {
		t.Fatalf("expected TransportError, got %v", err)
	}
}

// The application may have a client-side subscription for the channel of a
// server-side one. While it isn't subscribed the channel's events belong to the
// server-side one.
func TestServerSideSubscriptionBesideUnsubscribedOwn(t *testing.T) {
	for _, how := range []string{"connect", "push"} {
		t.Run(how, func(t *testing.T) {
			s := NewFakeServer(t)
			if how == "connect" {
				s.ConnectResult = &protocol.ConnectResult{
					Client: "fake-client",
					Subs:   map[string]*protocol.SubscribeResult{"news": {}},
				}
			}
			client := NewProtobufClient(s.URL(), Config{})
			t.Cleanup(client.Close)
			events := make(chan string, 16)
			client.OnConnected(func(ConnectedEvent) { events <- "connected" })
			client.OnSubscribed(func(e ServerSubscribedEvent) { events <- "subscribed " + e.Channel })
			client.OnPublication(func(e ServerPublicationEvent) { events <- "publication " + string(e.Data) })
			client.OnJoin(func(e ServerJoinEvent) { events <- "join " + e.Client })
			client.OnLeave(func(e ServerLeaveEvent) { events <- "leave " + e.Client })
			client.OnUnsubscribed(func(e ServerUnsubscribedEvent) { events <- "unsubscribed " + e.Channel })
			if _, err := client.NewSubscription("news"); err != nil {
				t.Fatal(err)
			}
			_ = client.Connect()
			expect := func(want string) {
				t.Helper()
				if e := waitCh(t, events, want); e != want {
					t.Fatalf("got %q, expected %q", e, want)
				}
			}
			expect("connected")
			if how == "push" {
				s.SendPush(&protocol.Push{Channel: "news", Subscribe: &protocol.Subscribe{}})
			}
			expect("subscribed news")
			s.PublishChannel("news", []byte("1"))
			expect("publication 1")
			s.SendPush(&protocol.Push{Channel: "news", Join: &protocol.Join{Info: &protocol.ClientInfo{Client: "c"}}})
			expect("join c")
			s.SendPush(&protocol.Push{Channel: "news", Leave: &protocol.Leave{Info: &protocol.ClientInfo{Client: "c"}}})
			expect("leave c")
			s.UnsubscribePush("news", 2000, "by server")
			expect("unsubscribed news")
		})
	}
}

// A subscribe that waits for a retry goes on waiting when the server's unsubscribe
// of the earlier subscription arrives.
func TestLateServerUnsubscribeKeepsRetryDelay(t *testing.T) {
	s := NewFakeServer(t)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Subscribe != nil {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 100, Message: "internal", Temporary: true}}
		}
		return nil
	}
	client := connectFakeClient(t, s, Config{})
	message := make(chan struct{}, 1)
	client.OnMessage(func(MessageEvent) { message <- struct{}{} })
	sub, err := client.NewSubscription("news", SubscriptionConfig{MinResubscribeDelay: time.Minute, MaxResubscribeDelay: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	failed := make(chan struct{}, 4)
	sub.OnError(func(SubscriptionErrorEvent) { failed <- struct{}{} })
	_ = sub.Subscribe()
	waitCh(t, failed, "subscribe error")
	s.UnsubscribePush("news", 2500, "by server")
	s.SendPush(&protocol.Push{Message: &protocol.Message{Data: []byte("1")}})
	waitCh(t, message, "message after the unsubscribe")
	time.Sleep(50 * time.Millisecond)
	if commands := subscriptionCommands(s, "news"); len(commands) != 1 {
		t.Fatalf("the server received %v, expected one subscribe", commands)
	}
}

// A handler may wait for the goroutine that calls Close.
func TestCloseDoesNotWaitForHandler(t *testing.T) {
	s := NewFakeServer(t)
	client := connectFakeClient(t, s, Config{})
	started, closed := make(chan struct{}, 1), make(chan struct{})
	client.OnMessage(func(MessageEvent) {
		started <- struct{}{}
		<-closed
	})
	disconnected := make(chan DisconnectedEvent, 1)
	client.OnDisconnected(func(e DisconnectedEvent) { disconnected <- e })
	s.SendPush(&protocol.Push{Message: &protocol.Message{Data: []byte("1")}})
	waitCh(t, started, "message")
	if !returnsWithin(2*time.Second, client.Close) {
		close(closed)
		t.Fatal("Close waited for the handler")
	}
	close(closed)
	waitCh(t, disconnected, "disconnected")
}

// What still waits in the queue when Close is called isn't delivered, and nothing
// comes after the disconnected event.
func TestCloseDropsQueuedMessages(t *testing.T) {
	for _, what := range []string{"publication", "join", "leave", "server publication", "message"} {
		t.Run(what, func(t *testing.T) {
			s := NewFakeServer(t)
			s.ConnectResult = &protocol.ConnectResult{
				Client: "fake-client",
				Subs:   map[string]*protocol.SubscribeResult{"server-side": {}},
			}
			client := NewProtobufClient(s.URL(), Config{})
			t.Cleanup(client.Close)
			events := make(chan string, 16)
			sub, err := client.NewSubscription("news")
			if err != nil {
				t.Fatal(err)
			}
			subscribed := make(chan struct{}, 1)
			sub.OnSubscribed(func(SubscribedEvent) { subscribed <- struct{}{} })
			sub.OnPublication(func(PublicationEvent) { events <- "publication" })
			sub.OnJoin(func(JoinEvent) { events <- "join" })
			sub.OnLeave(func(LeaveEvent) { events <- "leave" })
			client.OnPublication(func(ServerPublicationEvent) { events <- "server publication" })
			client.OnMessage(func(MessageEvent) { events <- "message" })
			client.OnDisconnected(func(DisconnectedEvent) { events <- "disconnected" })
			_ = sub.Subscribe()
			_ = client.Connect()
			waitCh(t, subscribed, "subscribed")

			// A handler runs, and the push waits behind it.
			started, release := make(chan struct{}), make(chan struct{})
			client.queueEvent(func() {
				close(started)
				<-release
			})
			waitCh(t, started, "handler")
			info := &protocol.ClientInfo{Client: "c"}
			s.SendPush(map[string]*protocol.Push{
				"publication":        {Channel: "news", Pub: &protocol.Publication{Data: []byte("1")}},
				"join":               {Channel: "news", Join: &protocol.Join{Info: info}},
				"leave":              {Channel: "news", Leave: &protocol.Leave{Info: info}},
				"server publication": {Channel: "server-side", Pub: &protocol.Publication{Data: []byte("1")}},
				"message":            {Message: &protocol.Message{Data: []byte("1")}},
			}[what])
			waitCondition(t, "the push to be queued", func() bool {
				client.eventQueue.mu.Lock()
				defer client.eventQueue.mu.Unlock()
				return client.eventQueue.head != nil
			})
			if !returnsWithin(2*time.Second, client.Close) {
				close(release)
				t.Fatal("Close waited for the handler")
			}
			close(release)
			client.eventQueue.waitClose()
			close(events)
			var got []string
			for e := range events {
				got = append(got, e)
			}
			if len(got) != 1 || got[0] != "disconnected" {
				t.Fatalf("got %v, expected only disconnected", got)
			}
		})
	}
}

// An error that waits in the queue is dropped too.
func TestCloseDropsQueuedError(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{MinReconnectDelay: time.Minute, MaxReconnectDelay: time.Minute})
	t.Cleanup(client.Close)
	events := make(chan string, 16)
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connected <- struct{}{} })
	client.OnError(func(e ErrorEvent) { events <- "error: " + e.Error.Error() })
	client.OnDisconnected(func(DisconnectedEvent) { events <- "disconnected" })
	_ = client.Connect()
	waitCh(t, connected, "connected")
	started, release := make(chan struct{}), make(chan struct{})
	client.queueEvent(func() {
		close(started)
		<-release
	})
	waitCh(t, started, "handler")
	s.mu.Lock()
	_ = s.current.WriteMessage(websocket.BinaryMessage, []byte{5, 0xff, 0xff, 0xff, 0xff, 0xff})
	s.mu.Unlock()
	waitCondition(t, "the error to be queued", func() bool { return client.State() == StateConnecting })
	client.Close()
	close(release)
	client.eventQueue.waitClose()
	close(events)
	var got []string
	for e := range events {
		got = append(got, e)
	}
	if len(got) != 1 || got[0] != "disconnected" {
		t.Fatalf("got %v, expected only disconnected", got)
	}
}

// Close may come while a push is being handled: the push has no effect then, its
// event would come after the disconnected event.
func TestServerSubscriptionPushDuringClose(t *testing.T) {
	s := NewFakeServer(t)
	s.ConnectResult = &protocol.ConnectResult{
		Client: "fake-client",
		Subs:   map[string]*protocol.SubscribeResult{"old": {}},
	}
	client := NewProtobufClient(s.URL(), Config{})
	t.Cleanup(client.Close)
	events := make(chan string, 4)
	client.OnSubscribed(func(e ServerSubscribedEvent) { events <- "subscribed " + e.Channel })
	client.OnUnsubscribed(func(e ServerUnsubscribedEvent) { events <- "unsubscribed " + e.Channel })
	_ = client.Connect()
	if e := waitCh(t, events, "subscribed"); e != "subscribed old" {
		t.Fatalf("got %q", e)
	}
	// As Close does first; its events are queued later.
	client.mu.Lock()
	tr, generation := client.transport, client.connGeneration.Load()
	client.setStateLocked(StateClosed)
	client.mu.Unlock()
	client.handlePush(tr, generation, &protocol.Push{Channel: "new", Subscribe: &protocol.Subscribe{}})
	client.handlePush(tr, generation, &protocol.Push{Channel: "old", Unsubscribe: &protocol.Unsubscribe{Code: 2000}})
	select {
	case e := <-events:
		t.Fatalf("got %q after the client was closed", e)
	default:
	}
	// Let Close do the rest.
	client.mu.Lock()
	client.setStateLocked(StateConnected)
	client.mu.Unlock()
}

// The same for what the server sends, when Disconnect comes while it is handled.
func TestServerPushDuringDisconnect(t *testing.T) {
	s := NewFakeServer(t)
	s.ConnectResult = &protocol.ConnectResult{
		Client: "fake-client",
		Subs:   map[string]*protocol.SubscribeResult{"news": {}},
	}
	client := NewProtobufClient(s.URL(), Config{})
	t.Cleanup(client.Close)
	events := make(chan string, 8)
	subscribed := make(chan struct{}, 1)
	client.OnSubscribed(func(ServerSubscribedEvent) { subscribed <- struct{}{} })
	client.OnDisconnected(func(DisconnectedEvent) { events <- "disconnected" })
	client.OnPublication(func(ServerPublicationEvent) { events <- "publication" })
	client.OnJoin(func(ServerJoinEvent) { events <- "join" })
	client.OnLeave(func(ServerLeaveEvent) { events <- "leave" })
	client.OnMessage(func(MessageEvent) { events <- "message" })
	_ = client.Connect()
	waitCh(t, subscribed, "subscribed")
	client.mu.Lock()
	tr, generation := client.transport, client.connGeneration.Load()
	client.mu.Unlock()
	_ = client.Disconnect()
	if e := waitCh(t, events, "disconnected"); e != "disconnected" {
		t.Fatalf("got %q", e)
	}
	// Read before the disconnect, handled after it.
	info := &protocol.ClientInfo{Client: "c"}
	pushes := []*protocol.Push{
		{Channel: "news", Pub: &protocol.Publication{Data: []byte("1")}},
		{Channel: "news", Join: &protocol.Join{Info: info}},
		{Channel: "news", Leave: &protocol.Leave{Info: info}},
		{Message: &protocol.Message{Data: []byte("1")}},
	}
	for _, push := range pushes {
		client.handlePush(tr, generation, push)
	}
	// The same when the client has connected again meanwhile.
	_ = client.Connect()
	waitCh(t, subscribed, "subscribed again")
	for _, push := range pushes {
		client.handlePush(tr, generation, push)
	}
	for len(events) > 0 {
		t.Errorf("%s after disconnected", <-events)
	}
}

// A push of an earlier connection must not reach a subscription that has subscribed
// again on a new one.
func TestOldPushAfterResubscribe(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	t.Cleanup(client.Close)
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan struct{}, 4)
	events := make(chan string, 8)
	sub.OnSubscribed(func(SubscribedEvent) { subscribed <- struct{}{} })
	sub.OnPublication(func(PublicationEvent) { events <- "publication" })
	sub.OnJoin(func(JoinEvent) { events <- "join" })
	sub.OnLeave(func(LeaveEvent) { events <- "leave" })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed")
	client.mu.Lock()
	tr, generation := client.transport, client.connGeneration.Load()
	client.mu.Unlock()
	_ = client.Disconnect()
	_ = client.Connect()
	waitCh(t, subscribed, "subscribed again")
	info := &protocol.ClientInfo{Client: "c"}
	for _, push := range []*protocol.Push{
		{Channel: "news", Pub: &protocol.Publication{Data: []byte("1"), Offset: 1}},
		{Channel: "news", Join: &protocol.Join{Info: info}},
		{Channel: "news", Leave: &protocol.Leave{Info: info}},
		{Channel: "news", Unsubscribe: &protocol.Unsubscribe{Code: 2000}},
	} {
		client.handlePush(tr, generation, push)
	}
	for len(events) > 0 {
		t.Errorf("%s of the earlier connection", <-events)
	}
	if state := sub.State(); state != SubStateSubscribed {
		t.Errorf("the subscription is %s after an old unsubscribe", state)
	}
}

// A subscription that subscribes at that moment isn't removed.
func TestRemoveSubscriptionDuringSubscribe(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{})
	t.Cleanup(client.Close)
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	removed := make(chan error, 1)
	go func() { removed <- client.RemoveSubscription(sub) }()
	time.Sleep(50 * time.Millisecond)
	// As Subscribe does.
	sub.mu.Lock()
	sub.state = SubStateSubscribing
	sub.mu.Unlock()
	client.mu.Unlock()
	if err := waitCh(t, removed, "RemoveSubscription"); err == nil {
		t.Fatal("removed a subscription that is subscribing")
	}
}

// Close unsubscribes the subscriptions it finds: it can't come between the checks of
// Subscribe and the change of the state, which would leave it subscribing forever.
func TestSubscribeDuringClose(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{})
	t.Cleanup(client.Close)
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	sub.mu.Lock() // Subscribe stops before it changes the state.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sub.Subscribe()
	}()
	time.Sleep(50 * time.Millisecond)
	if client.mu.TryLock() {
		// As Close does.
		client.setStateLocked(StateClosed)
		client.mu.Unlock()
	}
	sub.mu.Unlock()
	waitCh(t, done, "Subscribe")
	client.Close()
	if state := sub.State(); state != SubStateUnsubscribed {
		t.Fatalf("the subscription is %s after Close", state)
	}
}

func TestCloseFromEventHandler(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	closeReturned := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		client.Close()
		closeReturned <- struct{}{}
	})
	_ = client.Connect()
	select {
	case <-closeReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() called from OnConnected never returned")
	}
	if state := client.State(); state != StateClosed {
		t.Fatalf("expected closed, got %s", state)
	}
}

func TestCloseWithQueuedHandlerCallingClient(t *testing.T) {
	s := NewFakeServer(t)
	client := NewProtobufClient(s.URL(), Config{})
	handled := make(chan struct{})
	connectedCh := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })
	client.OnDisconnected(func(DisconnectedEvent) {
		// Runs after the client is closed.
		time.Sleep(10 * time.Millisecond)
		_ = client.State()
		close(handled)
	})
	_ = client.Connect()
	waitCh(t, connectedCh, "connected")

	if !returnsWithin(2*time.Second, client.Close) {
		t.Fatal("Close() blocked while a queued OnDisconnected handler called client.State()")
	}
	waitCh(t, handled, "the OnDisconnected handler")
}

// failingWriteTransport fails every write after running beforeFail, a hook to
// interleave a teardown with the failing write.
type failingWriteTransport struct {
	beforeFail func()
}

func (t *failingWriteTransport) Read() (*protocol.Reply, *disconnect, error) {
	select {}
}

func (t *failingWriteTransport) Write(*protocol.Command, time.Duration) error {
	if t.beforeFail != nil {
		t.beforeFail()
	}
	return errors.New("write failed")
}

func (t *failingWriteTransport) Close() error {
	return nil
}

func TestCallReturnsWhenSendFailsDuringTeardown(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{
		MinReconnectDelay: 10 * time.Second,
		MaxReconnectDelay: 20 * time.Second,
	})
	closeOnCleanup(t, client)
	ft := &failingWriteTransport{}
	ft.beforeFail = func() {
		// The connection is torn down while the command is written: the
		// teardown fails every pending request, this one included.
		client.mu.Lock()
		client.clearConnectedState()
		client.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	client.mu.Lock()
	client.state = StateConnected
	client.setTransportLocked(ft)
	client.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := client.Publish(ctx, "ch", []byte(`{}`))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error for a publish whose send failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Publish never returned after its send failed during a teardown, despite its 1s context")
	}
}

func TestSendDoesNotRaceWithDisconnect(t *testing.T) {
	client := NewProtobufClient("ws://127.0.0.1:1/connection/websocket", Config{
		MinReconnectDelay: 10 * time.Second,
		MaxReconnectDelay: 20 * time.Second,
	})
	closeOnCleanup(t, client)
	client.mu.Lock()
	client.state = StateConnected
	client.setTransportLocked(noopTransport{})
	client.mu.Unlock()

	// send runs without the client lock (Send, calls of subscriptions) while
	// Disconnect clears the transport. The goroutine shares no lock with the
	// test, so with -race an unsynchronized read of the transport is reported
	// whatever the timing.
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(ready)
		for i := 0; i < 100; i++ {
			_ = client.send(&protocol.Command{Send: &protocol.SendRequest{Data: []byte(`{}`)}})
		}
	}()
	<-ready
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	<-done
}

func TestSubscribeReplyDoesNotHoldSubscriptionLockForWaitingCalls(t *testing.T) {
	s := NewFakeServer(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseReply := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseReply)
	s.OnSubscribe = func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult {
		<-release
		return &protocol.SubscribeResult{}
	}
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	_ = sub.Subscribe()

	publishDone := make(chan error, 1)
	go func() {
		_, err := sub.Publish(context.Background(), []byte(`{}`))
		publishDone <- err
	}()
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		sub.mu.Lock()
		waiting := len(sub.subFutures)
		sub.mu.Unlock()
		if waiting == 1 && s.LastSubscribe() != nil {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("publish isn't waiting for the pending subscribe")
		}
	}

	// Hold the client lock, as Close does before it locks each subscription,
	// while the subscribe reply resolves the waiting publish.
	client.mu.Lock()
	releaseReply()
	var blocked, subscribed bool
	for deadline := time.Now().Add(2 * time.Second); !blocked && !subscribed && time.Now().Before(deadline); {
		stateCh := make(chan SubState, 1)
		go func() { stateCh <- sub.State() }()
		select {
		case state := <-stateCh:
			subscribed = state == SubStateSubscribed
		case <-time.After(time.Second):
			blocked = true
		}
	}
	client.mu.Unlock()
	if blocked {
		t.Fatal("the subscribe reply holds the subscription lock while the waiting publish waits for the client lock: Close would deadlock with it")
	}
	if !subscribed {
		t.Fatal("subscription not subscribed")
	}
	if err := waitCh(t, publishDone, "publish"); err != nil {
		t.Fatal(err)
	}
}

// A reply without an epoch means the server has no stream position for the
// channel: it must not drop a position the client already knows.
func TestSubscriptionKeepsEpochWhenSubscribeReplyHasNone(t *testing.T) {
	s := NewFakeServer(t)
	var subscribes atomic.Int32
	s.OnSubscribe = func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult {
		subscribes.Add(1)
		return &protocol.SubscribeResult{Recoverable: true}
	}
	client := NewProtobufClient(s.URL(), Config{MinReconnectDelay: 10 * time.Millisecond, MaxReconnectDelay: 20 * time.Millisecond})
	closeOnCleanup(t, client)
	_ = client.Connect()
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	published := make(chan struct{}, 1)
	sub.OnPublication(func(PublicationEvent) { published <- struct{}{} })
	_ = sub.Subscribe()
	waitCondition(t, "subscribed", func() bool { return sub.State() == SubStateSubscribed })
	s.SendPush(&protocol.Push{Channel: "news", Pub: &protocol.Publication{Offset: 1, Epoch: "e1", Data: []byte(`{}`)}})
	waitCh(t, published, "publication")

	// Two reconnects: the reply of the first one carries no epoch either, and
	// the position adopted from the publication must survive it.
	s.CloseConnection()
	waitCondition(t, "first resubscribe", func() bool { return subscribes.Load() >= 2 })
	s.CloseConnection()
	waitCondition(t, "second resubscribe", func() bool { return subscribes.Load() >= 3 })
	if req := s.LastSubscribe(); !req.Recover || req.Offset != 1 || req.Epoch != "e1" {
		t.Fatalf("a reply without an epoch must keep the known position, got recover=%v offset=%d epoch=%q", req.Recover, req.Offset, req.Epoch)
	}
}

// A publication's epoch is taken only together with the offset it belongs to.
func TestSubscriptionIgnoresPublicationEpochWithoutOffset(t *testing.T) {
	s := NewFakeServer(t)
	var subscribes atomic.Int32
	s.OnSubscribe = func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult {
		subscribes.Add(1)
		return &protocol.SubscribeResult{Recoverable: true, Epoch: "e1", Offset: 10}
	}
	client := NewProtobufClient(s.URL(), Config{MinReconnectDelay: 10 * time.Millisecond, MaxReconnectDelay: 20 * time.Millisecond})
	closeOnCleanup(t, client)
	_ = client.Connect()
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	published := make(chan struct{}, 1)
	sub.OnPublication(func(PublicationEvent) { published <- struct{}{} })
	_ = sub.Subscribe()
	waitCondition(t, "subscribed", func() bool { return sub.State() == SubStateSubscribed })

	s.SendPush(&protocol.Push{Channel: "news", Pub: &protocol.Publication{Epoch: "e2", Data: []byte(`{}`)}})
	waitCh(t, published, "publication")

	s.CloseConnection()
	waitCondition(t, "resubscribe", func() bool { return subscribes.Load() >= 2 })
	if req := s.LastSubscribe(); req.Epoch != "e1" {
		t.Fatalf("the subscription must keep the epoch of its own stream, got epoch=%q offset=%d", req.Epoch, req.Offset)
	}
}

// A subscribe reply has no epoch when the channel had no stream yet: the server
// sends the epoch with the first publication and checks it on recovery.
func TestSubscriptionRecoversWithEpochOfFirstPublication(t *testing.T) {
	s := NewFakeServer(t)
	var subscribes atomic.Int32
	s.OnSubscribe = func(string, *protocol.SubscribeRequest) *protocol.SubscribeResult {
		subscribes.Add(1)
		return &protocol.SubscribeResult{Recoverable: true}
	}
	client := NewProtobufClient(s.URL(), Config{MinReconnectDelay: 10 * time.Millisecond, MaxReconnectDelay: 20 * time.Millisecond})
	closeOnCleanup(t, client)
	_ = client.Connect()
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	published := make(chan struct{}, 2)
	sub.OnPublication(func(PublicationEvent) { published <- struct{}{} })
	_ = sub.Subscribe()
	waitCondition(t, "subscribed", func() bool { return sub.State() == SubStateSubscribed })

	s.SendPush(&protocol.Push{Channel: "news", Pub: &protocol.Publication{Offset: 1, Epoch: "e1", Data: []byte(`{}`)}})
	s.SendPush(&protocol.Push{Channel: "news", Pub: &protocol.Publication{Offset: 2, Data: []byte(`{}`)}})
	waitCh(t, published, "first publication")
	waitCh(t, published, "second publication")

	s.CloseConnection()
	waitCondition(t, "resubscribe", func() bool { return subscribes.Load() == 2 })
	if req := s.LastSubscribe(); !req.Recover || req.Offset != 2 || req.Epoch != "e1" {
		t.Fatalf("resubscribe must recover with the epoch of the first publication, got recover=%v offset=%d epoch=%q", req.Recover, req.Offset, req.Epoch)
	}
}

func TestRecoveredPublicationsOfEndedSessionNotDeliveredAgain(t *testing.T) {
	s := NewFakeServer(t)
	var subscribes atomic.Int32
	s.OnSubscribe = func(_ string, req *protocol.SubscribeRequest) *protocol.SubscribeResult {
		if subscribes.Add(1) == 1 {
			return &protocol.SubscribeResult{Recoverable: true, Epoch: "e1", Offset: 5}
		}
		// Like Centrifugo, a successful recovery replies with the requested
		// position and the publications after it.
		return &protocol.SubscribeResult{
			Recoverable: true, Epoch: "e1", Offset: req.Offset, WasRecovering: true, Recovered: true,
			Publications: []*protocol.Publication{
				{Offset: 6, Data: []byte(`{"n":6}`)},
				{Offset: 7, Data: []byte(`{"n":7}`)},
			},
		}
	}
	// No OnConnected handler: while the subscribed handler below is blocked, a
	// newer connection must get as far as resubscribing, and its connected event
	// would wait for that handler.
	client := NewProtobufClient(s.URL(), Config{MinReconnectDelay: 10 * time.Millisecond, MaxReconnectDelay: 20 * time.Millisecond})
	closeOnCleanup(t, client)
	_ = client.Connect()
	waitCondition(t, "connected", func() bool { return client.State() == StateConnected })
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHandler)
	subscribed := make(chan struct{}, 4)
	var subscribedEvents atomic.Int32
	sub.OnSubscribed(func(SubscribedEvent) {
		if subscribedEvents.Add(1) == 2 {
			// The subscribed handler of the first recovery is slow.
			entered <- struct{}{}
			<-release
		}
		subscribed <- struct{}{}
	})
	var mu sync.Mutex
	var delivered []string
	sub.OnPublication(func(e PublicationEvent) {
		mu.Lock()
		delivered = append(delivered, string(e.Data))
		mu.Unlock()
	})

	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed")
	_ = client.Disconnect()
	_ = client.Connect()
	waitCh(t, entered, "the subscribed handler of the first recovery")

	// Meanwhile the connection is replaced, and the next subscribed session
	// recovers the same publications.
	_ = client.Disconnect()
	_ = client.Connect()
	waitCondition(t, "the second recovery", func() bool {
		sub.mu.Lock()
		defer sub.mu.Unlock()
		return sub.subscribedSession == 3
	})
	releaseHandler()
	waitCh(t, subscribed, "the first recovery's subscribed event")
	waitCh(t, subscribed, "the second recovery's subscribed event")
	waitCondition(t, "recovered publications", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered) >= 2
	})
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 2 || delivered[0] != `{"n":6}` || delivered[1] != `{"n":7}` {
		t.Fatalf("recovered publications must be delivered once, got %v", delivered)
	}
}

func TestSubscribeRacingUnsubscribeIsNotRejectedAsAlreadySubscribed(t *testing.T) {
	s := NewFakeServer(t)
	var serverMu sync.Mutex
	serverSubscribed := false
	var rejected atomic.Int32
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		serverMu.Lock()
		defer serverMu.Unlock()
		switch {
		case cmd.Subscribe != nil:
			// Like Centrifugo: a subscribe to a channel the connection is
			// subscribed to already is rejected with 105.
			if serverSubscribed {
				rejected.Add(1)
				return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 105, Message: "already subscribed"}}
			}
			serverSubscribed = true
		case cmd.Unsubscribe != nil:
			serverSubscribed = false
		}
		return nil
	}
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan struct{}, 64)
	sub.OnSubscribed(func(SubscribedEvent) {
		select {
		case subscribed <- struct{}{}:
		default:
		}
	})
	waitSubscribed := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for sub.State() != SubStateSubscribed {
			if rejected.Load() > 0 {
				// The server still has the subscription: reported below.
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("not subscribed, state %s", sub.State())
			}
			if sub.State() == SubStateUnsubscribed {
				_ = sub.Subscribe()
			}
			select {
			case <-subscribed:
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	// Unsubscribe and Subscribe from two goroutines at once, many times: the
	// subscribe must never reach the server before the unsubscribe.
	for i := 0; i < 3000 && rejected.Load() == 0; i++ {
		waitSubscribed()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = sub.Unsubscribe()
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = sub.Subscribe()
		}()
		close(start)
		wg.Wait()
	}
	if n := rejected.Load(); n > 0 {
		t.Fatalf("a subscribe reached the server before the unsubscribe of the same subscription and was rejected as already subscribed (%d times)", n)
	}
}

func TestCloseUnsubscribesThenReportsDisconnect(t *testing.T) {
	s := NewFakeServer(t)
	s.ConnectResult = &protocol.ConnectResult{
		Client: "fake-client",
		Subs:   map[string]*protocol.SubscribeResult{"server-side": {}},
	}
	client := NewProtobufClient(s.URL(), Config{})
	t.Cleanup(client.Close)

	var closing atomic.Bool
	events := make(chan string, 8)
	record := func(event string) {
		if closing.Load() {
			events <- event
		}
	}
	connected := make(chan struct{}, 1)
	client.OnConnected(func(ConnectedEvent) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})
	client.OnDisconnected(func(DisconnectedEvent) { record("client disconnected") })
	client.OnSubscribing(func(ServerSubscribingEvent) { record("server-side subscribing") })
	client.OnUnsubscribed(func(ServerUnsubscribedEvent) { record("server-side unsubscribed") })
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
	sub.OnSubscribing(func(SubscribingEvent) { record("sub subscribing") })
	sub.OnUnsubscribed(func(UnsubscribedEvent) { record("sub unsubscribed") })

	_ = client.Connect()
	waitCh(t, connected, "connected")
	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed")

	closing.Store(true)
	client.Close()
	var got []string
	for len(got) == 0 || got[len(got)-1] != "client disconnected" {
		got = append(got, waitCh(t, events, "event of Close"))
	}
	// Nothing comes after the disconnect.
	client.eventQueue.waitClose()
	if len(events) > 0 {
		t.Fatalf("events of Close: %s after %v", <-events, got)
	}
	// Close unsubscribes, then reports the disconnect, without moving the
	// subscriptions through subscribing.
	want := []string{"sub unsubscribed", "server-side unsubscribed", "client disconnected"}
	if len(got) != len(want) {
		t.Fatalf("events of Close: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events of Close: got %v, want %v", got, want)
		}
	}
	if state := client.State(); state != StateClosed {
		t.Fatalf("expected closed state, got %s", state)
	}
}

func TestOutdatedSubscribeErrorDoesNotUnsubscribeNewAttempt(t *testing.T) {
	s := NewFakeServer(t)
	var subscribes atomic.Int32
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Subscribe != nil && subscribes.Add(1) == 1 {
			return &protocol.Reply{Id: cmd.Id, Error: &protocol.Error{Code: 103, Message: "permission denied"}}
		}
		return nil
	}
	client := connectFakeClient(t, s, Config{})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	sub.OnError(func(SubscriptionErrorEvent) {
		// While the first subscribe's permanent error is handled, the
		// application unsubscribes and subscribes again.
		once.Do(func() {
			_ = sub.Unsubscribe()
			_ = sub.Subscribe()
		})
	})
	subscribed := make(chan struct{}, 1)
	sub.OnSubscribed(func(SubscribedEvent) {
		select {
		case subscribed <- struct{}{}:
		default:
		}
	})
	_ = sub.Subscribe()
	waitCh(t, subscribed, "subscribed by the new attempt")
	time.Sleep(50 * time.Millisecond)
	if state := sub.State(); state != SubStateSubscribed {
		t.Fatalf("the error of the old subscribe was applied to the new attempt: state %s", state)
	}
}

func TestCloseDuringConnectFailsWaitingCallsAndReportsDisconnect(t *testing.T) {
	s := NewFakeServer(t)
	connectReceived := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseConnect := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseConnect)
	s.OnCommand = func(cmd *protocol.Command) *protocol.Reply {
		if cmd.Connect != nil {
			select {
			case connectReceived <- struct{}{}:
			default:
			}
			<-release
		}
		return nil
	}
	client := NewProtobufClient(s.URL(), Config{ReadTimeout: 3 * time.Second})
	events := make(chan string, 4)
	client.OnDisconnected(func(DisconnectedEvent) { events <- "disconnected" })
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	sub.OnUnsubscribed(func(UnsubscribedEvent) { events <- "unsubscribed" })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, connectReceived, "connect")

	callErr := make(chan error, 1)
	client.onConnect(func(err error) { callErr <- err })
	client.Close()
	select {
	case err := <-callErr:
		if !errors.Is(err, ErrClientDisconnected) {
			t.Fatalf("expected ErrClientDisconnected for a call waiting for the connect, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a call waiting for the connect wasn't failed by Close")
	}
	// Close unsubscribes first, then reports the disconnect.
	if ev := waitCh(t, events, "the unsubscribed event"); ev != "unsubscribed" {
		t.Fatalf("expected the unsubscribed event first, got %s", ev)
	}
	if ev := waitCh(t, events, "the disconnected event"); ev != "disconnected" {
		t.Fatalf("expected the disconnected event after unsubscribed, got %s", ev)
	}

	// A call racing with Close that gets to the client after it.
	client.onConnect(func(err error) { callErr <- err })
	select {
	case err := <-callErr:
		if !errors.Is(err, ErrClientClosed) {
			t.Fatalf("expected ErrClientClosed for a call after Close, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a call after Close waits instead of failing")
	}
}

func TestCallCompletesWithReplyReceivedBeforeTimeout(t *testing.T) {
	s := NewFakeServer(t)
	const readTimeout = 150 * time.Millisecond
	client := connectFakeClient(t, s, Config{ReadTimeout: readTimeout})
	sub, err := client.NewSubscription("news")
	if err != nil {
		t.Fatal(err)
	}
	subscribedCh := make(chan struct{}, 1)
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
	waitCh(t, subscribedCh, "subscribed")

	// Keep the reader busy, like a suspended process: the publish reply waits
	// unprocessed while the call's timeout fires.
	s.PublishChannel("news", []byte(`{}`))
	waitCh(t, inHandler, "publication handler")
	resultCh := make(chan error, 1)
	go func() {
		_, err := client.Publish(context.Background(), "x", []byte(`{}`))
		resultCh <- err
	}()
	time.Sleep(readTimeout + 25*time.Millisecond)
	close(releaseHandler)

	if err := waitCh(t, resultCh, "publish result"); err != nil {
		t.Fatalf("publish failed with %v although its reply was received when the timeout fired", err)
	}
}

// Recovery against the real server: after a successful recovery Centrifugo sends
// the requested position as the reply's offset, so the stored position has to
// come from the recovered publications. Publishing only while the client is
// disconnected makes a position that goes back show up as duplicates on the
// next recovery.
// The stored position against a real server: what the subscribe reply of a
// channel without publications carries, what the first publication makes of it,
// and that recovery across a reconnect keeps it. The rules the SDK follows are
// the server's own (see Subscription.handlePublication).
func TestRecoveryPositionOnRealServer(t *testing.T) {
	channel := "test_recovery_position_" + randString(10)
	publisher := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
	defer publisher.Close()
	_ = publisher.Connect()

	client := NewProtobufClient("ws://localhost:8000/connection/websocket", fastReconnectConfig())
	defer client.Close()
	sub, err := client.NewSubscription(channel, SubscriptionConfig{Recoverable: true})
	if err != nil {
		t.Fatal(err)
	}
	published := make(chan struct{}, 8)
	sub.OnPublication(func(PublicationEvent) { published <- struct{}{} })
	subscribedCh := make(chan SubscribedEvent, 8)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribedCh <- e })
	_ = client.Connect()
	_ = sub.Subscribe()
	first := waitCh(t, subscribedCh, "subscribed")

	if first.StreamPosition == nil {
		t.Fatalf("a recoverable subscription must report its stream position, got %+v", first)
	}
	replyEpoch := first.StreamPosition.Epoch
	if first.StreamPosition.Offset != 0 {
		t.Fatalf("a channel without publications starts at offset 0, got %d", first.StreamPosition.Offset)
	}
	t.Logf("subscribe reply of a channel without publications: epoch=%q offset=%d", replyEpoch, first.StreamPosition.Offset)

	if _, err := publisher.Publish(context.Background(), channel, []byte(`{"n":1}`)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	waitCh(t, published, "first publication")

	sub.mu.Lock()
	offset, epoch := sub.offset, sub.epoch
	sub.mu.Unlock()
	t.Logf("position after the first publication: epoch=%q offset=%d", epoch, offset)
	if offset != 1 {
		t.Fatalf("the first publication moves the position to offset 1, got %d", offset)
	}
	if replyEpoch != "" && epoch != replyEpoch {
		t.Fatalf("the epoch of the reply must be kept, got %q want %q", epoch, replyEpoch)
	}
	if replyEpoch == "" && epoch == "" {
		t.Fatal("a reply without an epoch must be filled from the first publication, got an empty epoch")
	}

	// Publications missed while disconnected are recovered, and the position
	// follows them without the epoch changing.
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= 3; i++ {
		if _, err := publisher.Publish(context.Background(), channel, []byte(fmt.Sprintf(`{"n":%d}`, i))); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	_ = client.Connect()
	if ev := waitCh(t, subscribedCh, "resubscribed"); !ev.WasRecovering || !ev.Recovered {
		t.Fatalf("expected a successful recovery, got %+v", ev)
	}
	waitCh(t, published, "recovered publication 2")
	waitCh(t, published, "recovered publication 3")

	sub.mu.Lock()
	offsetAfter, epochAfter := sub.offset, sub.epoch
	sub.mu.Unlock()
	if offsetAfter != 3 {
		t.Fatalf("after recovery the position is the stream top, got %d", offsetAfter)
	}
	if epochAfter != epoch {
		t.Fatalf("the epoch must not change while the stream lives, got %q want %q", epochAfter, epoch)
	}
}

func TestRepeatedRecoveryWithoutLivePublicationsHasNoDuplicates(t *testing.T) {
	channel := "test_repeated_recovery_" + randString(10)
	publisher := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
	defer publisher.Close()
	_ = publisher.Connect()

	client := NewProtobufClient("ws://localhost:8000/connection/websocket", fastReconnectConfig())
	defer client.Close()
	sub, err := client.NewSubscription(channel, SubscriptionConfig{Recoverable: true})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var received []int
	sub.OnPublication(func(e PublicationEvent) {
		var n int
		if _, err := fmt.Sscanf(string(e.Data), `{"n":%d}`, &n); err != nil {
			t.Errorf("unexpected publication data %q", e.Data)
			return
		}
		mu.Lock()
		received = append(received, n)
		mu.Unlock()
	})
	subscribedCh := make(chan SubscribedEvent, 8)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribedCh <- e })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, subscribedCh, "subscribed")

	published := 0
	for round := 1; round <= 3; round++ {
		if err := client.Disconnect(); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			published++
			if _, err := publisher.Publish(context.Background(), channel, []byte(fmt.Sprintf(`{"n":%d}`, published))); err != nil {
				t.Fatalf("publish: %v", err)
			}
		}
		_ = client.Connect()
		if ev := waitCh(t, subscribedCh, "resubscribed"); !ev.WasRecovering || !ev.Recovered {
			t.Fatalf("round %d: expected a successful recovery, got %+v", round, ev)
		}
		waitCondition(t, "recovered publications", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(received) >= published
		})
	}
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(received) != published {
		t.Fatalf("expected %d publications, each once, got %v", published, received)
	}
	for i, n := range received {
		if n != i+1 {
			t.Fatalf("publications out of order or duplicated: %v", received)
		}
	}
}

// testToken returns an HS256 connection token signed with the secret of the
// docker-compose Centrifugo.
func testToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	encode := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(data)
	}
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
	}
	unsigned := encode(map[string]string{"alg": "HS256", "typ": "JWT"}) + "." + encode(claims)
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte(unsigned))
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// testServerAPI calls the server API of the docker-compose Centrifugo and
// returns the result.
func testServerAPI(t *testing.T, method string, params any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://localhost:8000/api/"+method, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "test-api-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("api %s: %v", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatalf("api %s: status %d: %v", method, resp.StatusCode, err)
	}
	if reply.Error != nil {
		t.Fatalf("api %s: %d %s", method, reply.Error.Code, reply.Error.Message)
	}
	return reply.Result
}

// testServerVersion returns the version of the docker-compose Centrifugo.
func testServerVersion(t *testing.T) (major, minor, patch int) {
	t.Helper()
	var info struct {
		Nodes []struct {
			Version string `json:"version"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(testServerAPI(t, "info", map[string]any{}), &info); err != nil || len(info.Nodes) == 0 {
		t.Fatalf("unexpected info result: %v", err)
	}
	if _, err := fmt.Sscanf(info.Nodes[0].Version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("unexpected server version %q: %v", info.Nodes[0].Version, err)
	}
	return major, minor, patch
}

func TestUnrecoverablePositionWithoutGetStateReportsNotRecovered(t *testing.T) {
	channel := "smallhistory:test_unrecoverable_" + randString(10)
	publisher := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
	defer publisher.Close()
	_ = publisher.Connect()

	client := NewProtobufClient("ws://localhost:8000/connection/websocket", fastReconnectConfig())
	defer client.Close()
	sub, err := client.NewSubscription(channel, SubscriptionConfig{Recoverable: true})
	if err != nil {
		t.Fatal(err)
	}
	publications := make(chan string, 16)
	sub.OnPublication(func(e PublicationEvent) { publications <- string(e.Data) })
	subscribedCh := make(chan SubscribedEvent, 4)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribedCh <- e })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, subscribedCh, "subscribed")

	publish := func(data string) {
		t.Helper()
		if _, err := publisher.Publish(context.Background(), channel, []byte(data)); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	publish(`{"n":1}`)
	if got := waitCh(t, publications, "live publication"); got != `{"n":1}` {
		t.Fatalf("unexpected publication %s", got)
	}

	// The channel's history keeps 2 publications: 5 published while
	// disconnected make the position unrecoverable.
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	for n := 2; n <= 6; n++ {
		publish(fmt.Sprintf(`{"n":%d}`, n))
	}
	_ = client.Connect()
	if ev := waitCh(t, subscribedCh, "resubscribed"); !ev.WasRecovering || ev.Recovered {
		t.Fatalf("expected a failed recovery (WasRecovering without Recovered), got %+v", ev)
	}

	publish(`{"n":7}`)
	if got := waitCh(t, publications, "live publication after the failed recovery"); got != `{"n":7}` {
		t.Fatalf("expected only live publications after a failed recovery, got %s", got)
	}
	if state := sub.State(); state != SubStateSubscribed {
		t.Fatalf("expected subscribed, got %s", state)
	}
}

// deltaTestPayload returns publication data that differs little between
// consecutive n, so the server sends fossil deltas.
func deltaTestPayload(n int) string {
	return fmt.Sprintf(`{"n":%d,"text":"%s"}`, n, strings.Repeat("centrifugo ", 20))
}

func TestRecoveryWithFossilDeltaDeliversExactData(t *testing.T) {
	channel := "test_delta_recovery_" + randString(10)
	publisher := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
	defer publisher.Close()
	_ = publisher.Connect()

	client := NewProtobufClient("ws://localhost:8000/connection/websocket", fastReconnectConfig())
	defer client.Close()
	errCh := make(chan error, 4)
	client.OnError(func(e ErrorEvent) {
		select {
		case errCh <- e.Error:
		default:
		}
	})
	sub, err := client.NewSubscription(channel, SubscriptionConfig{Recoverable: true, Delta: DeltaTypeFossil})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var received []string
	sub.OnPublication(func(e PublicationEvent) {
		mu.Lock()
		received = append(received, string(e.Data))
		mu.Unlock()
	})
	subscribedCh := make(chan SubscribedEvent, 4)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribedCh <- e })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, subscribedCh, "subscribed")
	sub.mu.Lock()
	negotiated := sub.deltaNegotiated
	sub.mu.Unlock()
	if !negotiated {
		t.Fatal("fossil delta wasn't negotiated")
	}

	var expected []string
	publish := func(n int) {
		t.Helper()
		data := deltaTestPayload(n)
		expected = append(expected, data)
		if _, err := publisher.Publish(context.Background(), channel, []byte(data)); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	waitReceived := func(label string) {
		t.Helper()
		waitCondition(t, label, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(received) >= len(expected)
		})
	}

	for n := 1; n <= 3; n++ {
		publish(n)
	}
	waitReceived("live publications")
	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	for n := 4; n <= 6; n++ {
		publish(n)
	}
	_ = client.Connect()
	if ev := waitCh(t, subscribedCh, "resubscribed"); !ev.WasRecovering || !ev.Recovered {
		t.Fatalf("expected a successful recovery, got %+v", ev)
	}
	waitReceived("recovered publications")
	for n := 7; n <= 9; n++ {
		publish(n)
	}
	waitReceived("live publications after the recovery")
	time.Sleep(100 * time.Millisecond)

	select {
	case err := <-errCh:
		t.Fatalf("unexpected error: %v", err)
	default:
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != len(expected) {
		t.Fatalf("expected %d publications, got %d", len(expected), len(received))
	}
	for i := range expected {
		if received[i] != expected[i] {
			t.Fatalf("publication %d decoded to %q, published %q", i+1, received[i], expected[i])
		}
	}
}

// A recovery that returns no publications, from a position whose publication
// the client never received: the next publication must not be a delta against
// it (centrifugal/centrifuge#629).
func TestDeltaAfterRecoveryWithoutPublications(t *testing.T) {
	if major, minor, patch := testServerVersion(t); major < 6 || (major == 6 && (minor < 9 || (minor == 9 && patch < 6))) {
		t.Skipf("needs Centrifugo 6.9.6 or newer (centrifugal/centrifuge#629), got %d.%d.%d", major, minor, patch)
	}
	channel := "test_delta_empty_recovery_" + randString(10)
	publisher := NewProtobufClient("ws://localhost:8000/connection/websocket", Config{})
	defer publisher.Close()
	_ = publisher.Connect()
	if _, err := publisher.Publish(context.Background(), channel, []byte(deltaTestPayload(1))); err != nil {
		t.Fatalf("publish: %v", err)
	}

	client := NewProtobufClient("ws://localhost:8000/connection/websocket", fastReconnectConfig())
	defer client.Close()
	errCh := make(chan error, 4)
	client.OnError(func(e ErrorEvent) {
		select {
		case errCh <- e.Error:
		default:
		}
	})
	sub, err := client.NewSubscription(channel, SubscriptionConfig{Recoverable: true, Delta: DeltaTypeFossil})
	if err != nil {
		t.Fatal(err)
	}
	publications := make(chan string, 4)
	sub.OnPublication(func(e PublicationEvent) { publications <- string(e.Data) })
	subscribedCh := make(chan SubscribedEvent, 4)
	sub.OnSubscribed(func(e SubscribedEvent) { subscribedCh <- e })
	_ = client.Connect()
	_ = sub.Subscribe()
	waitCh(t, subscribedCh, "subscribed at the stream top")

	if err := client.Disconnect(); err != nil {
		t.Fatal(err)
	}
	_ = client.Connect()
	if ev := waitCh(t, subscribedCh, "resubscribed"); !ev.WasRecovering || !ev.Recovered {
		t.Fatalf("expected a successful recovery, got %+v", ev)
	}
	if _, err := publisher.Publish(context.Background(), channel, []byte(deltaTestPayload(2))); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case got := <-publications:
		if got != deltaTestPayload(2) {
			t.Fatalf("publication decoded to %q, published %q", got, deltaTestPayload(2))
		}
	case err := <-errCh:
		// E.g. a DeltaError: the server sent a delta against a publication the
		// client never received.
		t.Fatalf("error instead of the publication after the recovery: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for the publication after the recovery")
	}
	if state := client.State(); state != StateConnected {
		t.Fatalf("expected connected, got %s", state)
	}
}

// fastReconnectConfig returns a Config with short reconnect delays so stress
// tests do not spend most of their time waiting for backoff timers.
func fastReconnectConfig() Config {
	return Config{
		MinReconnectDelay: 50 * time.Millisecond,
		MaxReconnectDelay: 200 * time.Millisecond,
		ReadTimeout:       2 * time.Second,
		HandshakeTimeout:  time.Second,
	}
}

// TestStress_CloseWhileReconnecting verifies that Close() called while the
// client is in a reconnect loop (bad server address) always completes promptly
// and never hangs. This is the scenario that triggered issue #105: the cbQueue
// dispatch goroutine must not stall between reconnect attempts.
func TestStress_CloseWhileReconnecting(t *testing.T) {
	const iterations = 30
	for i := 0; i < iterations; i++ {
		client := NewJsonClient("ws://localhost:9000/connection/websocket", fastReconnectConfig())
		client.OnConnecting(func(ConnectingEvent) {})
		client.OnError(func(ErrorEvent) {})
		_ = client.Connect()

		// Randomise how long the reconnect loop runs before we shut it down.
		time.Sleep(time.Duration(rand.Intn(15)) * time.Millisecond)

		done := make(chan struct{})
		go func() {
			client.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: Close() hung while client was reconnecting", i)
		}
	}
}

// TestStress_ConcurrentCloseWhileReconnecting is the same scenario as above
// but Close() is called from several goroutines simultaneously to surface
// races on the client state machine and the cbQueue.
func TestStress_ConcurrentCloseWhileReconnecting(t *testing.T) {
	const iterations = 20
	const closers = 5
	for i := 0; i < iterations; i++ {
		client := NewJsonClient("ws://localhost:9000/connection/websocket", fastReconnectConfig())
		client.OnConnecting(func(ConnectingEvent) {})
		client.OnError(func(ErrorEvent) {})
		_ = client.Connect()
		time.Sleep(time.Duration(rand.Intn(10)) * time.Millisecond)

		var wg sync.WaitGroup
		for j := 0; j < closers; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				client.Close()
			}()
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: concurrent Close() calls hung", i)
		}
	}
}

// TestStress_RepeatedForcedReconnects connects to a real server and forces N
// disconnect-then-reconnect cycles, waiting for a successful reconnect each
// time. It verifies the reconnect path — including cbQueue handler dispatch —
// completes reliably under repeated churn and that every cycle fires exactly
// one connected event.
func TestStress_RepeatedForcedReconnects(t *testing.T) {
	const cycles = 25

	var connectedCount atomic.Int32
	connectedCh := make(chan struct{}, cycles+1)

	client := NewJsonClient(
		"ws://localhost:8000/connection/websocket?cf_protocol_version=v2",
		fastReconnectConfig(),
	)
	defer client.Close()
	client.OnConnecting(func(ConnectingEvent) {})
	client.OnConnected(func(ConnectedEvent) {
		connectedCount.Add(1)
		connectedCh <- struct{}{}
	})
	client.OnError(func(ErrorEvent) {})

	_ = client.Connect()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("initial connect timed out")
	}

	for i := 0; i < cycles; i++ {
		client.handleDisconnect(&disconnect{
			Code:      connectingTransportClosed,
			Reason:    "stress-test-forced-disconnect",
			Reconnect: true,
		})
		select {
		case <-connectedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: reconnect timed out", i)
		}
	}

	if got := int(connectedCount.Load()); got != cycles+1 {
		t.Fatalf("expected %d connected events, got %d", cycles+1, got)
	}
}

// TestStress_AllHandlersDuringReconnect registers every available client
// handler, forces many reconnect cycles and verifies that the handler call
// counts are self-consistent: every connecting event must be followed by
// exactly one connected event, and the cbQueue must never stall even with
// all handler slots occupied.
func TestStress_AllHandlersDuringReconnect(t *testing.T) {
	const cycles = 20

	var (
		connectingCount atomic.Int32
		connectedCount  atomic.Int32
		errorCount      atomic.Int32
	)
	connectedCh := make(chan struct{}, cycles+1)

	client := NewJsonClient(
		"ws://localhost:8000/connection/websocket?cf_protocol_version=v2",
		fastReconnectConfig(),
	)
	defer client.Close()

	client.OnConnecting(func(ConnectingEvent) { connectingCount.Add(1) })
	client.OnConnected(func(ConnectedEvent) {
		connectedCount.Add(1)
		connectedCh <- struct{}{}
	})
	client.OnDisconnected(func(DisconnectedEvent) {})
	client.OnError(func(e ErrorEvent) { errorCount.Add(1) })

	_ = client.Connect()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("initial connect timed out")
	}

	for i := 0; i < cycles; i++ {
		client.handleDisconnect(&disconnect{
			Code:      connectingTransportClosed,
			Reason:    "stress-test-forced-disconnect",
			Reconnect: true,
		})
		select {
		case <-connectedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: reconnect timed out (connecting=%d connected=%d)",
				i, connectingCount.Load(), connectedCount.Load())
		}
	}

	if got, want := int(connectedCount.Load()), cycles+1; got != want {
		t.Fatalf("connected events: got %d, want %d", got, want)
	}
	// Every reconnect fires a connecting event; the initial Connect() also does.
	if got := int(connectingCount.Load()); got < cycles+1 {
		t.Fatalf("connecting events: got %d, want at least %d", got, cycles+1)
	}
}

// TestStress_ReconnectWithSlowHandlers verifies that the reconnect loop
// completes even when every handler sleeps briefly. This guards against
// regressions where a slow handler permanently stalls runHandlerSync and
// prevents scheduleReconnectLocked from being reached.
func TestStress_ReconnectWithSlowHandlers(t *testing.T) {
	const cycles = 10
	const handlerDelay = 5 * time.Millisecond

	connectedCh := make(chan struct{}, cycles+1)

	client := NewJsonClient(
		"ws://localhost:8000/connection/websocket?cf_protocol_version=v2",
		fastReconnectConfig(),
	)
	defer client.Close()

	client.OnConnecting(func(ConnectingEvent) { time.Sleep(handlerDelay) })
	client.OnConnected(func(ConnectedEvent) {
		time.Sleep(handlerDelay)
		connectedCh <- struct{}{}
	})
	client.OnError(func(ErrorEvent) { time.Sleep(handlerDelay) })

	_ = client.Connect()
	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("initial connect timed out")
	}

	for i := 0; i < cycles; i++ {
		client.handleDisconnect(&disconnect{
			Code:      connectingTransportClosed,
			Reason:    "stress-test-forced-disconnect",
			Reconnect: true,
		})
		// Allow extra time per cycle for the handler delays.
		select {
		case <-connectedCh:
		case <-time.After(15 * time.Second):
			t.Fatalf("cycle %d: reconnect timed out with slow handlers", i)
		}
	}
}

// TestStress_ReconnectWithSubscriptions subscribes to a channel, forces many
// reconnects and verifies that the subscription resubscribes successfully after
// each one. This exercises the interaction between the reconnect path, the
// cbQueue and subscription state management under churn.
func TestStress_ReconnectWithSubscriptions(t *testing.T) {
	const cycles = 15

	connectedCh := make(chan struct{}, cycles+1)
	subscribedCh := make(chan struct{}, cycles+1)

	client := NewJsonClient(
		"ws://localhost:8000/connection/websocket?cf_protocol_version=v2",
		fastReconnectConfig(),
	)
	defer client.Close()

	sub, err := client.NewSubscription("stress_reconnect_sub")
	if err != nil {
		t.Fatal(err)
	}
	sub.OnSubscribed(func(SubscribedEvent) { subscribedCh <- struct{}{} })
	sub.OnSubscribing(func(SubscribingEvent) {})
	sub.OnUnsubscribed(func(UnsubscribedEvent) {})

	client.OnConnecting(func(ConnectingEvent) {})
	client.OnConnected(func(ConnectedEvent) { connectedCh <- struct{}{} })
	client.OnError(func(ErrorEvent) {})

	_ = client.Connect()
	_ = sub.Subscribe()

	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("initial connect timed out")
	}
	select {
	case <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("initial subscribe timed out")
	}

	for i := 0; i < cycles; i++ {
		client.handleDisconnect(&disconnect{
			Code:      connectingTransportClosed,
			Reason:    "stress-test-forced-disconnect",
			Reconnect: true,
		})
		select {
		case <-connectedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: reconnect timed out", i)
		}
		select {
		case <-subscribedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: resubscribe timed out", i)
		}
	}
}

func TestLogLevel(t *testing.T) {
	cases := []struct {
		name            string
		configuredLevel LogLevel
		requestedLevel  LogLevel
		enabled         bool
	}{
		{
			"configured with debug, requested trace",
			LogLevelDebug,
			LogLevelTrace,
			false,
		},
		{
			"configured with none, requested trace",
			LogLevelNone,
			LogLevelTrace,
			false,
		},
		{
			"configured with none, requested dabug",
			LogLevelNone,
			LogLevelDebug,
			false,
		},
		{
			"configured with trace, requested debug",
			LogLevelTrace,
			LogLevelDebug,
			true,
		},
		{
			"configured with debug, requested debug",
			LogLevelDebug,
			LogLevelDebug,
			true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := NewJsonClient("ws://localhost:9000/connection/websocket", Config{
				LogLevel: tc.configuredLevel,
			})

			got := client.logLevelEnabled(tc.requestedLevel)
			if got != tc.enabled {
				t.Errorf("expected %v got %v", tc.enabled, got)
			}
		})
	}
}

// noopTransport is a transport whose Write always succeeds without actually
// sending anything anywhere, so sendAsync's ReadTimeout goroutine gets
// started without needing a real connection.
type noopTransport struct{}

func (noopTransport) Read() (*protocol.Reply, *disconnect, error)  { return nil, nil, io.EOF }
func (noopTransport) Write(*protocol.Command, time.Duration) error { return nil }
func (noopTransport) Close() error                                 { return nil }

// TestClient_RequestCallbackNotInvokedTwiceOnTimeoutRace is a regression test
// for a race where a reply arriving at almost the same moment its ReadTimeout
// fired could invoke the same request's callback twice: once from handle()
// with the real reply, once from the sendAsync timeout goroutine with
// ErrTimeout. Since callers resolve via a buffered channel of size 1, the
// second invocation used to block forever, leaking a goroutine.
//
// The callback below sleeps briefly after being invoked to widen the window
// between "request found pending" and "request removed from the map" -
// before the fix that window spanned the callback's own execution, so any
// concurrent racer would still find the request present and invoke it too.
// With the fix, the request is popped from the map atomically before its
// callback runs, so a concurrent racer always finds it already gone.
func TestClient_RequestCallbackNotInvokedTwiceOnTimeoutRace(t *testing.T) {
	config := Config{ReadTimeout: time.Microsecond}
	c := NewJsonClient("ws://localhost:9000/connection/websocket", config)
	c.transport = noopTransport{}
	c.closeCh = make(chan struct{})

	const iterations = 20
	for i := 0; i < iterations; i++ {
		cmd := &protocol.Command{Id: uint32(i + 1)}
		var calls int32
		done := make(chan struct{}, 2)
		cb := func(reply *protocol.Reply, err error) {
			atomic.AddInt32(&calls, 1)
			time.Sleep(20 * time.Millisecond)
			done <- struct{}{}
		}

		if err := c.sendAsync(cmd, cb); err != nil {
			t.Fatalf("sendAsync: %v", err)
		}
		// Deliver the real reply concurrently with the sendAsync-spawned
		// ReadTimeout goroutine, which fires almost immediately given the
		// tiny ReadTimeout configured above.
		c.handle(nil, &protocol.Reply{Id: cmd.Id})

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("request %d: callback was never invoked", cmd.Id)
		}
		// Give the loser of the race a chance to (incorrectly) also fire.
		time.Sleep(30 * time.Millisecond)
		if got := atomic.LoadInt32(&calls); got != 1 {
			t.Fatalf("request %d: callback invoked %d times, want 1", cmd.Id, got)
		}
	}
}

func (*failingWriteTransport) waitOpen() error              { return nil }
func (*failingWriteTransport) reachedServer() bool          { return true }
func (*failingWriteTransport) worksBothWays() bool          { return true }
func (*failingWriteTransport) transportType() TransportType { return TransportWebsocket }

func (noopTransport) waitOpen() error              { return nil }
func (noopTransport) reachedServer() bool          { return true }
func (noopTransport) worksBothWays() bool          { return true }
func (noopTransport) transportType() TransportType { return TransportWebsocket }
