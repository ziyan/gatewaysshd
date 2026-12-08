package gateway_test

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ziyan/gatewaysshd/db"
	"github.com/ziyan/gatewaysshd/db/dbtest"
	"github.com/ziyan/gatewaysshd/util/deferutil"
)

// startEchoServer listens on loopback and echoes every connection, standing
// in for an egress destination outside the gateway
func startEchoServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %s", err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
	})
	go func() {
		defer deferutil.Recover()
		for {
			socket, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer deferutil.Recover()
				defer func() {
					_ = socket.Close()
				}()
				_, _ = io.Copy(socket, socket)
			}()
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("failed to split address: %s", err)
	}
	return port
}

func closedPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %s", err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	if err := listener.Close(); err != nil {
		t.Fatalf("failed to close listener: %s", err)
	}
	return port
}

func assertEcho(t *testing.T, client *ssh.Client, address string) {
	t.Helper()
	tunnel, err := client.Dial("tcp", address)
	if err != nil {
		t.Fatalf("failed to egress to %s: %s", address, err)
	}
	defer func() {
		_ = tunnel.Close()
	}()
	message := []byte("hello from behind the gateway")
	if _, err := tunnel.Write(message); err != nil {
		t.Fatalf("failed to write: %s", err)
	}
	echo := make([]byte, len(message))
	if _, err := io.ReadFull(tunnel, echo); err != nil {
		t.Fatalf("failed to read: %s", err)
	}
	if !bytes.Equal(echo, message) {
		t.Fatalf("expected %q, got %q", message, echo)
	}
}

// assertEchoAfterHalfClose ends the request with a half-close, which must not
// cut off the reply still on its way back
func assertEchoAfterHalfClose(t *testing.T, client *ssh.Client, address string) {
	t.Helper()
	tunnel, err := client.Dial("tcp", address)
	if err != nil {
		t.Fatalf("failed to egress to %s: %s", address, err)
	}
	defer func() {
		_ = tunnel.Close()
	}()
	message := []byte("request then end of stream")
	if _, err := tunnel.Write(message); err != nil {
		t.Fatalf("failed to write: %s", err)
	}
	halfCloser, ok := tunnel.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("expected the tunnel to support CloseWrite")
	}
	if err := halfCloser.CloseWrite(); err != nil {
		t.Fatalf("failed to close write: %s", err)
	}
	echo, err := io.ReadAll(tunnel)
	if err != nil {
		t.Fatalf("failed to read: %s", err)
	}
	if !bytes.Equal(echo, message) {
		t.Fatalf("expected %q, got %q", message, echo)
	}
}

func runCommandExpectingFailure(t *testing.T, client *ssh.Client, command string) {
	t.Helper()
	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("failed to create session: %s", err)
	}
	defer func() {
		_ = session.Close()
	}()
	if output, err := session.Output(command); err == nil {
		t.Fatalf("expected %q to fail, got %q", command, output)
	}
}

func TestGatewayEgress(t *testing.T) {
	t.Parallel()
	address, caSigner, _, database, release := startTestGateway(t)
	defer release()

	echoPort := startEchoServer(t)

	// a controller certificate carries no permit-port-forwarding: the rule
	// alone grants egress
	controller := dialTestGateway(t, address, newCertSigner(t, caSigner, "controller", nil), "controller")
	defer func() {
		_ = controller.Close()
	}()
	if _, err := controller.Dial("tcp", "localhost:"+echoPort); err == nil {
		t.Fatal("expected egress to be refused without a rule")
	}

	extensions := map[string]string{"permit-port-forwarding": ""}
	bob := dialTestGateway(t, address, newCertSigner(t, caSigner, "bob", extensions), "bob")
	defer func() {
		_ = bob.Close()
	}()
	runCommandExpectingFailure(t, bob, "addEgressRule localhost "+echoPort)
	runCommandExpectingFailure(t, controller, "listEgressRules")

	if _, err := database.PutUser(t.Context(), "root", func(user *db.User) error {
		user.Administrator = true
		return nil
	}); err != nil {
		t.Fatalf("failed to mark root as administrator: %s", err)
	}
	root := dialTestGateway(t, address, newCertSigner(t, caSigner, "root", extensions), "root")
	defer func() {
		_ = root.Close()
	}()
	runCommandExpectingFailure(t, root, "addEgressRule localhost 0")
	runCommandExpectingFailure(t, root, "addEgressRule *.example.com 443")
	_ = runCommand(t, root, "addEgressRule LocalHost "+echoPort)

	if output := runCommand(t, bob, "listEgressRules"); !strings.Contains(output, `"host": "localhost"`) || !strings.Contains(output, `"createdBy": "root"`) {
		t.Fatalf("unexpected listEgressRules output: %q", output)
	}

	assertEcho(t, controller, "localhost:"+echoPort)
	assertEcho(t, controller, "LOCALHOST.:"+echoPort)
	assertEchoAfterHalfClose(t, controller, "localhost:"+echoPort)
	// only the host as written in the rule is allowed, not what it resolves to
	if _, err := controller.Dial("tcp", "127.0.0.1:"+echoPort); err == nil {
		t.Fatal("expected egress to an address outside the rules to be refused")
	}

	// an allowed destination that refuses the connection fails the channel
	// open instead of handing the client a dead channel
	refusingPort := closedPort(t)
	_ = runCommand(t, root, "addEgressRule 127.0.0.1 "+refusingPort)
	if _, err := controller.Dial("tcp", "127.0.0.1:"+refusingPort); err == nil {
		t.Fatal("expected egress to a closed port to fail")
	}
	// the failed dial does not break the connection
	assertEcho(t, controller, "localhost:"+echoPort)

	_ = runCommand(t, root, "deleteEgressRule localhost "+echoPort)
	runCommandExpectingFailure(t, root, "deleteEgressRule localhost "+echoPort)
	if _, err := controller.Dial("tcp", "localhost:"+echoPort); err == nil {
		t.Fatal("expected egress to be refused after the rule was deleted")
	}
}

// TestGatewayMeshEgress proves a rule added on one node lets a user on
// another node egress from the node it is connected to.
func TestGatewayMeshEgress(t *testing.T) {
	t.Parallel()
	database, release := dbtest.AcquireDatabase(t)
	defer release()

	peerCaSigner := newTestSigner(t)
	userCaSignerA := newTestSigner(t)
	userCaSignerB := newTestSigner(t)

	addressA, _, releaseA := startTestNode(t, database, userCaSignerA, peerCaSigner, "node-a", "")
	defer releaseA()
	addressB, _, releaseB := startTestNode(t, database, userCaSignerB, peerCaSigner, "node-b", "")
	defer releaseB()

	echoPort := startEchoServer(t)

	if _, err := database.PutUser(t.Context(), "root", func(user *db.User) error {
		user.Administrator = true
		return nil
	}); err != nil {
		t.Fatalf("failed to mark root as administrator: %s", err)
	}
	root := dialTestGateway(t, addressA, newCertSigner(t, userCaSignerA, "root", map[string]string{"permit-port-forwarding": ""}), "root")
	defer func() {
		_ = root.Close()
	}()
	_ = runCommand(t, root, "addEgressRule localhost "+echoPort)

	controller := dialTestGateway(t, addressB, newCertSigner(t, userCaSignerB, "controller", nil), "controller")
	defer func() {
		_ = controller.Close()
	}()

	// node b reloads the rules on its own interval
	deadline := time.Now().Add(10 * time.Second)
	for {
		tunnel, err := controller.Dial("tcp", net.JoinHostPort("localhost", echoPort))
		if err == nil {
			_ = tunnel.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node b never allowed the rule added on node a: %s", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	assertEcho(t, controller, "localhost:"+echoPort)

	_ = runCommand(t, root, "deleteEgressRule localhost "+echoPort)
	deadline = time.Now().Add(10 * time.Second)
	for {
		tunnel, err := controller.Dial("tcp", "localhost:"+echoPort)
		if err != nil {
			break
		}
		_ = tunnel.Close()
		if time.Now().After(deadline) {
			t.Fatal("node b kept allowing the rule deleted on node a")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
