package gateway

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/ziyan/gatewaysshd/db"
)

func TestNormalizeEgressHost(t *testing.T) {
	t.Parallel()
	valid := map[string]string{
		"Portal.Example.COM":  "portal.example.com",
		"portal.example.com.": "portal.example.com",
		"127.0.0.1":           "127.0.0.1",
		"[::1]":               "::1",
		"0:0:0:0:0:0:0:1":     "::1",
		"my_host-1":           "my_host-1",
	}
	for input, expected := range valid {
		normalized, err := normalizeEgressHost(input)
		if err != nil || normalized != expected {
			t.Errorf("normalizeEgressHost(%q) = %q, %v, expected %q", input, normalized, err, expected)
		}
	}
	for _, input := range []string{"", ".", "a..b", "-a.com", "a-.com", "a b.com", "a/b", "*.example.com", "host:443"} {
		if normalized, err := normalizeEgressHost(input); err == nil {
			t.Errorf("normalizeEgressHost(%q) = %q, expected an error", input, normalized)
		}
	}
}

func TestParseEgressPort(t *testing.T) {
	t.Parallel()
	if port, err := parseEgressPort("443"); err != nil || port != 443 {
		t.Fatalf("unexpected port %d, %v", port, err)
	}
	for _, input := range []string{"0", "65536", "-1", "https", ""} {
		if _, err := parseEgressPort(input); err == nil {
			t.Errorf("parseEgressPort(%q) expected an error", input)
		}
	}
}

func TestLookupEgress(t *testing.T) {
	t.Parallel()
	instance := &gateway{egressRules: &egressRuleCache{}}
	if _, ok := instance.lookupEgress("portal.example.com", 443); ok {
		t.Fatal("expected no egress before the rules are loaded")
	}
	instance.egressRules.replace([]*db.EgressRule{{Host: "portal.example.com", Port: 443}})
	if destination, ok := instance.lookupEgress("PORTAL.example.com.", 443); !ok || destination.host != "portal.example.com" {
		t.Fatalf("expected egress to be allowed, got %+v, %v", destination, ok)
	}
	for _, port := range []uint32{0, 80, 65536 + 443} {
		if _, ok := instance.lookupEgress("portal.example.com", port); ok {
			t.Errorf("expected port %d to be refused", port)
		}
	}
	if _, ok := instance.lookupEgress("api.portal.example.com", 443); ok {
		t.Fatal("expected a subdomain to be refused")
	}
}

// pipeChannel is an ssh.Channel over one end of a net.Pipe
type pipeChannel struct {
	net.Conn
}

func (self pipeChannel) CloseWrite() error {
	return self.Close()
}

func (self pipeChannel) SendRequest(string, bool, []byte) (bool, error) {
	return false, nil
}

func (self pipeChannel) Stderr() io.ReadWriter {
	return nil
}

func TestBridgeHalfCloseWithoutHalfCloseSocket(t *testing.T) {
	t.Parallel()
	socket, socketPeer := net.Pipe()
	channelEnd, channelPeer := net.Pipe()
	bridged := make(chan struct{})
	go func() {
		defer close(bridged)
		bridgeHalfClose(socket, pipeChannel{Conn: channelEnd})
	}()

	go func() {
		_, _ = channelPeer.Write([]byte("ping"))
	}()
	buffer := make([]byte, 4)
	if _, err := io.ReadFull(socketPeer, buffer); err != nil || string(buffer) != "ping" {
		t.Fatalf("socket read %q, %v, expected ping", buffer, err)
	}

	if err := socketPeer.Close(); err != nil {
		t.Fatalf("close socket: %v", err)
	}
	select {
	case <-bridged:
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not end after the socket closed")
	}
	_ = channelPeer.Close()
}
