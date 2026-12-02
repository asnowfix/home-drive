package mqtt

import (
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	mochi "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

// startEmbeddedBroker starts an embedded MQTT broker on an ephemeral port
// and returns the broker address (tcp://host:port). The broker is stopped
// on test cleanup.
func startEmbeddedBroker(t *testing.T) (string, *mochi.Server) {
	t.Helper()

	s := mochi.New(&mochi.Options{
		InlineClient: true,
	})

	if err := s.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatalf("failed to add auth hook: %v", err)
	}

	// Find an ephemeral port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	tcp := listeners.NewTCP(listeners.Config{
		ID:      "test",
		Address: addr,
	})
	if err := s.AddListener(tcp); err != nil {
		t.Fatalf("failed to add TCP listener: %v", err)
	}

	go func() {
		if err := s.Serve(); err != nil {
			// Serve returns error on close, which is expected during cleanup.
			_ = err
		}
	}()

	// Deliberately not closeBrokerQuiesced: with InlineClient the mochi
	// inline client is permanently registered in s.Clients, so Clients.Len()
	// never drops below 1 and the helper would always wait its full 5s and
	// fail the test (#203). Callers close their paho client first (defer or
	// LIFO t.Cleanup), so the connect/Close overlap of #198 does not arise.
	t.Cleanup(func() {
		_ = s.Close()
	})

	return fmt.Sprintf("tcp://%s", addr), s
}

// subscribeInline subscribes via the mochi inline client and sends received
// payloads to the returned channel. This is the correct way to use mochi's
// inline subscription API.
func subscribeInline(t *testing.T, srv *mochi.Server, filter string) <-chan []byte {
	t.Helper()
	ch := make(chan []byte, 20)
	if err := srv.Subscribe(filter, 1, func(_ *mochi.Client, _ packets.Subscription, pk packets.Packet) {
		// Copy payload to avoid data races with mochi internals.
		payload := make([]byte, len(pk.Payload))
		copy(payload, pk.Payload)
		ch <- payload
	}); err != nil {
		t.Fatalf("subscribe error for %s: %v", filter, err)
	}
	return ch
}

// subscribeInlineWithTopic subscribes and includes the topic in received messages.
func subscribeInlineWithTopic(t *testing.T, srv *mochi.Server, filter string) <-chan receivedMsg {
	t.Helper()
	ch := make(chan receivedMsg, 20)
	if err := srv.Subscribe(filter, 1, func(_ *mochi.Client, _ packets.Subscription, pk packets.Packet) {
		payload := make([]byte, len(pk.Payload))
		copy(payload, pk.Payload)
		ch <- receivedMsg{
			topic:   pk.TopicName,
			payload: payload,
		}
	}); err != nil {
		t.Fatalf("subscribe error for %s: %v", filter, err)
	}
	return ch
}

type receivedMsg struct {
	topic   string
	payload []byte
}

// closeBrokerQuiesced stops an embedded mochi broker only after every client
// session has gone, so Server.Close cannot overlap a live or connecting
// session. mochi v2.7.9 is unsafe in that overlap, in two ways:
//
//   - attachClient calls ClientsWg.Add(1) from the accept goroutine, while
//     Server.Close calls ClientsWg.Wait() on the same group. An Add racing a
//     Wait is a WaitGroup misuse and trips -race (issue #198).
//   - Clients.GetByListener read-locks and then calls Clients.Len, which
//     read-locks again. If a disconnecting client's Clients.Delete queues a
//     writer in between, both deadlock (the 600 s hang of issue #91).
//
// Callers must stop their own clients first; this helper then waits (bounded)
// for the broker to observe the disconnects before closing it.
func closeBrokerQuiesced(t *testing.T, srv *mochi.Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for srv.Clients.Len() > 0 || atomic.LoadInt64(&srv.Info.ClientsConnected) > 0 {
		if time.Now().After(deadline) {
			t.Errorf("broker still has %d client(s) after 5s; closing anyway", srv.Clients.Len())
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = srv.Close()
}
