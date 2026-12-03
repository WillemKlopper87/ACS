package mtp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"
)

// startLimitedMQTT starts a plaintext MQTT transport on loopback with the
// given resource-limit overrides and stops it when the test ends.
func startLimitedMQTT(t *testing.T, cfg MQTTConfig) *MQTT {
	t.Helper()
	cfg.Addr = "127.0.0.1:0"
	cfg.ControllerTopic = "/usp/controller"
	cfg.ControllerEndpointID = testControllerEID
	cfg.AllowPlaintext = true
	m, err := NewMQTT(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx, newRecordingHandler()); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = m.Stop(context.Background())
	})
	return m
}

func dialMQTT(t *testing.T, m *MQTT) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", m.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", m.Addr(), err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// closedWithin reports whether the server closes conn (EOF or reset)
// within d. A read deadline expiring means the server kept it open.
func closedWithin(t *testing.T, conn net.Conn, d time.Duration) bool {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(d))
	buf := make([]byte, 64)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue // e.g. a CONNACK or DISCONNECT ahead of the close
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return false
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return false
		}
		return true // io.EOF, connection reset, ...
	}
}

// maxRemainingLength is the largest MQTT variable-byte-integer value
// (268,435,455), encoded.
var maxRemainingLength = []byte{0xFF, 0xFF, 0xFF, 0x7F}

func TestMQTTPacketSizeCapMatchesWebSocket(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{})
	if got := m.server.Options.Capabilities.MaximumPacketSize; got != defaultMaxRecordBytes {
		t.Fatalf("MaximumPacketSize = %d, want %d (the WebSocket record cap)", got, defaultMaxRecordBytes)
	}
}

// TestMQTTOversizedConnectRefusedBeforeAllocation sends only the fixed
// header of a CONNECT claiming a 256 MiB body. mochi rejects a declared
// remaining length above MaximumPacketSize in ReadFixedHeader, before
// ReadPacket's make([]byte, Remaining); the observable proof is that the
// server closes the socket at once instead of sitting in io.ReadFull
// waiting for the body until the CONNECT deadline.
func TestMQTTOversizedConnectRefusedBeforeAllocation(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{ConnectTimeout: 30 * time.Second})
	conn := dialMQTT(t, m)
	hdr := append([]byte{0x10}, maxRemainingLength...)
	if _, err := conn.Write(hdr); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if !closedWithin(t, conn, 2*time.Second) {
		t.Fatal("server kept the connection open after an oversized CONNECT header; it is waiting to read (and has allocated) the body")
	}
}

// TestMQTTOversizedPublishAfterConnectDisconnects covers the same cap
// for an already-connected client.
func TestMQTTOversizedPublishAfterConnectDisconnects(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{})
	conn := dialMQTT(t, m)
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(buildMQTTConnectPacket("oversize-publisher")); err != nil {
		t.Fatal(err)
	}
	if code := readMQTTConnackCode(t, conn); code != 0 {
		t.Fatalf("CONNACK = %#x, want accepted", code)
	}
	// PUBLISH QoS0 with a remaining length one byte over the cap.
	n := defaultMaxRecordBytes
	var vbi []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		vbi = append(vbi, b)
		if n == 0 {
			break
		}
	}
	if _, err := conn.Write(append([]byte{0x30}, vbi...)); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(t, conn, 2*time.Second) {
		t.Fatal("server kept the connection open after an oversized PUBLISH header")
	}
}

// TestMQTTConnectTimeoutClosesIdleSocket: a socket that never sends
// CONNECT is closed after ConnectTimeout rather than held forever.
func TestMQTTConnectTimeoutClosesIdleSocket(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{ConnectTimeout: 300 * time.Millisecond})
	conn := dialMQTT(t, m)
	if !closedWithin(t, conn, 3*time.Second) {
		t.Fatal("idle pre-CONNECT socket was not closed after ConnectTimeout")
	}
}

// TestMQTTPendingConnectCap: at most MaxPendingConnects sockets may sit
// before CONNECT; extra ones are closed immediately, and a slot is
// released once a client completes CONNECT.
func TestMQTTPendingConnectCap(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{MaxPendingConnects: 2, ConnectTimeout: 30 * time.Second})
	a := dialMQTT(t, m)
	b := dialMQTT(t, m)
	// Give the accept loop time to admit both before the third dial.
	time.Sleep(100 * time.Millisecond)
	c := dialMQTT(t, m)
	if !closedWithin(t, c, 2*time.Second) {
		t.Fatal("third pre-CONNECT socket was admitted over MaxPendingConnects=2")
	}

	// a completes CONNECT: its pending slot is released.
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := a.Write(buildMQTTConnectPacket("pending-cap-a")); err != nil {
		t.Fatal(err)
	}
	if code := readMQTTConnackCode(t, a); code != 0 {
		t.Fatalf("CONNACK = %#x, want accepted", code)
	}
	d := dialMQTT(t, m)
	if closedWithin(t, d, 300*time.Millisecond) {
		t.Fatal("socket refused although a pending slot was released by a completed CONNECT")
	}
	_ = b.Close()
	_ = d.Close()
}

// TestMQTTMaxConnectionsCap: once MaxConnections sockets are open, more
// are closed at accept.
func TestMQTTMaxConnectionsCap(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{MaxConnections: 1, ConnectTimeout: 30 * time.Second})
	a := dialMQTT(t, m)
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := a.Write(buildMQTTConnectPacket("max-conn-a")); err != nil {
		t.Fatal(err)
	}
	if code := readMQTTConnackCode(t, a); code != 0 {
		t.Fatalf("CONNACK = %#x, want accepted", code)
	}
	b := dialMQTT(t, m)
	if !closedWithin(t, b, 2*time.Second) {
		t.Fatal("second socket admitted over MaxConnections=1")
	}
	_ = a.Close()
	// The slot frees once the server notices a closed; a new client then
	// gets in.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", m.Addr(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if !closedWithin(t, c, 200*time.Millisecond) {
			_ = c.Close()
			return
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("connection slot never released after the client closed")
		}
	}
}

// selfSignedTLS returns a server config with a throwaway loopback cert.
func selfSignedTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
}

// TestMQTTPendingConnectCapReleasedOverTLS: with TLS the broker sees a
// *tls.Conn; its SetDeadline must still reach the limit wrapper so a
// completed CONNECT frees the pending slot.
func TestMQTTPendingConnectCapReleasedOverTLS(t *testing.T) {
	m, err := NewMQTT(MQTTConfig{
		Addr: "127.0.0.1:0", ControllerTopic: "/usp/controller", ControllerEndpointID: testControllerEID,
		TLS: selfSignedTLS(t), MaxPendingConnects: 1, ConnectTimeout: 30 * time.Second,
	}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx, newRecordingHandler()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(context.Background()) }()

	a, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", m.Addr(), &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // throwaway test cert
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := a.Write(buildMQTTConnectPacket("tls-pending-a")); err != nil {
		t.Fatal(err)
	}
	if code := readMQTTConnackCode(t, a); code != 0 {
		t.Fatalf("CONNACK = %#x, want accepted", code)
	}
	b := dialMQTT(t, m)
	if closedWithin(t, b, 300*time.Millisecond) {
		t.Fatal("socket refused although the TLS client completed CONNECT")
	}
	_ = b.Close()
}

// TestMQTTPendingConnectCapPerSource: one source IP may hold at most
// MaxPendingPerSource pre-CONNECT sockets, even with global slots free.
func TestMQTTPendingConnectCapPerSource(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{MaxPendingConnects: 10, MaxPendingPerSource: 2, ConnectTimeout: 30 * time.Second})
	_ = dialMQTT(t, m)
	_ = dialMQTT(t, m)
	time.Sleep(100 * time.Millisecond)
	c := dialMQTT(t, m)
	if !closedWithin(t, c, 2*time.Second) {
		t.Fatal("third pre-CONNECT socket from one source admitted over MaxPendingPerSource=2")
	}
}

// TestMQTTZeroKeepaliveIsBounded: a client that connects with keepalive 0
// (mochi sets no deadline) is disconnected after MaxIdle of silence rather
// than holding its connection slot forever.
func TestMQTTZeroKeepaliveIsBounded(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{MaxIdle: 500 * time.Millisecond, ConnectTimeout: 30 * time.Second})
	conn := dialMQTT(t, m)
	pkt := buildMQTTConnectPacket("zero-keepalive")
	pkt[10], pkt[11] = 0x00, 0x00 // keep alive: 0 (no deadline requested)
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(pkt); err != nil {
		t.Fatal(err)
	}
	if code := readMQTTConnackCode(t, conn); code != 0 {
		t.Fatalf("CONNACK = %#x, want accepted", code)
	}
	if !closedWithin(t, conn, 5*time.Second) {
		t.Fatal("silent keepalive-0 client was never disconnected")
	}
}

// TestMQTTLongKeepaliveIsBounded: the largest keepalive (65535 s) is held
// to MaxIdle as well.
func TestMQTTLongKeepaliveIsBounded(t *testing.T) {
	m := startLimitedMQTT(t, MQTTConfig{MaxIdle: 500 * time.Millisecond, ConnectTimeout: 30 * time.Second})
	conn := dialMQTT(t, m)
	pkt := buildMQTTConnectPacket("long-keepalive")
	pkt[10], pkt[11] = 0xFF, 0xFF // keep alive: 65535 s
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(pkt); err != nil {
		t.Fatal(err)
	}
	if code := readMQTTConnackCode(t, conn); code != 0 {
		t.Fatalf("CONNACK = %#x, want accepted", code)
	}
	if !closedWithin(t, conn, 5*time.Second) {
		t.Fatal("silent client with keepalive 65535 was not disconnected after MaxIdle")
	}
}

func TestMQTTSourceKeyGroupsIPv6By64(t *testing.T) {
	cases := map[string]string{
		"192.0.2.7":                "192.0.2.7",
		"::ffff:192.0.2.7":         "192.0.2.7",
		"2001:db8:1:2:aaaa::1":     "2001:db8:1:2::/64",
		"2001:db8:1:2:bbbb:cc::99": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":          "2001:db8:1:3::/64",
	}
	for in, want := range cases {
		if got := sourceKey(netip.MustParseAddr(in)); got != want {
			t.Errorf("sourceKey(%s) = %s, want %s", in, got, want)
		}
	}
}
