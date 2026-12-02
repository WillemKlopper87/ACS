package mtp

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"acs/internal/usp"

	"github.com/mochi-mqtt/server/v2/packets"
)

// In the lab profile there is no certificate identity, but one MQTT client
// connection is still one agent: once it has spoken as an EndpointID it may
// not switch to another (security review, batch 1, finding 1).
func TestMQTTLabBindsClientToFirstEndpointID(t *testing.T) {
	m, err := NewMQTT(MQTTConfig{Addr: "127.0.0.1:0", ControllerTopic: "/usp/controller", ControllerEndpointID: testControllerEID, AllowPlaintext: true}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	h := newRecordingHandler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx, h); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(context.Background()) }()

	cl := newMQTTAgentClient(t, m, "lab-agent", 5)
	publish := func(from string) {
		t.Helper()
		wire, err := usp.EncodeRecord(usp.EndpointID(from), testControllerEID, []byte("payload"))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.server.InjectPacket(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish},
			TopicName:   "/usp/controller",
			Payload:     wire,
			Properties:  packets.Properties{ResponseTopic: "/usp/" + from, ContentType: ContentTypeUSP},
		}); err != nil {
			t.Fatalf("InjectPacket: %v", err)
		}
	}

	publish("os::agent-one")
	waitFor(t, h.received, "first OnRecord")
	publish("os::agent-two")
	time.Sleep(300 * time.Millisecond)

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.records) != 1 {
		t.Fatalf("records delivered = %d, want 1: a client switched EndpointID mid-connection", len(h.records))
	}
	if got := h.records[0].Conn.Endpoint(); got != "os::agent-one" {
		t.Fatalf("connection endpoint = %q, want os::agent-one", got)
	}
}

// Lab topic rules: an agent publishes only to the controller, and may not
// read the controller topic (every agent's records) or use wildcards that
// cover it or every agent's replies.
func TestMQTTLabTopicACL(t *testing.T) {
	m, err := NewMQTT(MQTTConfig{Addr: "127.0.0.1:0", ControllerTopic: "/usp/controller", ControllerEndpointID: testControllerEID, AllowPlaintext: true}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	cl := newMQTTAgentClient(t, m, "lab-acl", 4)
	cases := []struct {
		topic string
		write bool
		want  bool
	}{
		{"/usp/controller", true, true},
		{"/usp/controller/reply-to=%2Fusp%2Fagent", true, true},
		{"/usp/agent-other", true, false}, // forging controller messages to another agent
		{"/usp/controller", false, false},
		{"/usp/controller/#", false, false},
		{"/usp/#", false, false},
		{"#", false, false},
		{"/usp/+", false, false},
		{"$share/g/usp/controller", false, false}, // MQTT 5 shared subscription
		{"$SHARE/g/#", false, false},
		{"$queue/usp/controller", false, false},
		{"$SYS/broker/clients", false, false},
		{"/usp/agent-one", false, true},
		{"/usp/agent-one/#", false, true},
	}
	for _, tc := range cases {
		if got := m.authHook.OnACLCheck(cl, tc.topic, tc.write); got != tc.want {
			t.Errorf("OnACLCheck(%q, write=%v) = %v, want %v", tc.topic, tc.write, got, tc.want)
		}
	}
}
