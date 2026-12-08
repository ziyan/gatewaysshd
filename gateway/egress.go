package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ziyan/gatewaysshd/db"
	"github.com/ziyan/gatewaysshd/util/deferutil"
)

const (
	// how often each node reloads the egress rules, which bounds how long a
	// rule added or deleted on another node takes to apply here
	defaultEgressRuleRefreshInterval = 30 * time.Second

	egressDialTimeout = 10 * time.Second
)

var (
	ErrInvalidEgressHost = errors.New("gateway: invalid egress host")
	ErrInvalidEgressPort = errors.New("gateway: invalid egress port")
)

type egressDestination struct {
	host string
	port uint16
}

// egressRuleCache holds the allowed destinations in memory, so a tunnel
// request does not cost a database roundtrip across the mesh
type egressRuleCache struct {
	lock         sync.RWMutex
	destinations map[egressDestination]struct{}

	// held across the database read and the replace, so a slow periodic
	// reload cannot overwrite the newer rules an administrator just wrote
	refreshLock sync.Mutex
}

func (self *egressRuleCache) contains(destination egressDestination) bool {
	self.lock.RLock()
	defer self.lock.RUnlock()
	_, ok := self.destinations[destination]
	return ok
}

func (self *egressRuleCache) replace(rules []*db.EgressRule) {
	destinations := make(map[egressDestination]struct{}, len(rules))
	for _, rule := range rules {
		destinations[egressDestination{host: rule.Host, port: rule.Port}] = struct{}{}
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	self.destinations = destinations
}

// normalizeEgressHost lowercases a hostname and drops its trailing dot, and
// prints an ip address in its canonical form, so a request matches a rule
// regardless of how the client spelled it
func normalizeEgressHost(host string) (string, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if address := net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")); address != nil {
		return address.String(), nil
	}
	if host == "" || len(host) > 253 {
		return "", ErrInvalidEgressHost
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", ErrInvalidEgressHost
		}
		for _, character := range label {
			isLetterOrDigit := (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9')
			if !isLetterOrDigit && character != '-' && character != '_' {
				return "", ErrInvalidEgressHost
			}
		}
	}
	return host, nil
}

func parseEgressPort(port string) (uint16, error) {
	value, err := strconv.ParseUint(port, 10, 16)
	if err != nil || value == 0 {
		return 0, ErrInvalidEgressPort
	}
	return uint16(value), nil
}

func (self *gateway) refreshEgressRules(ctx context.Context) error {
	self.egressRules.refreshLock.Lock()
	defer self.egressRules.refreshLock.Unlock()
	rules, err := self.database.ListEgressRules(ctx)
	if err != nil {
		return err
	}
	self.egressRules.replace(rules)
	return nil
}

// runEgressRuleRefresh keeps the cached rules in step with the database. A
// failed reload keeps the previous rules, and a node that never loaded them
// allows no egress at all.
func (self *gateway) runEgressRuleRefresh(ctx context.Context) {
	interval := self.settings.EgressRuleRefreshInterval
	if interval <= 0 {
		interval = defaultEgressRuleRefreshInterval
	}
	for {
		refreshContext, cancel := context.WithTimeout(ctx, interval)
		err := self.refreshEgressRules(refreshContext)
		cancel()
		if err != nil {
			log.Warningf("failed to load egress rules: %s", err)
		}
		select {
		case <-self.done:
			return
		case <-time.After(interval):
		}
	}
}

// lookupEgress returns the destination to dial when host:port is allowed
func (self *gateway) lookupEgress(host string, port uint32) (egressDestination, bool) {
	if port == 0 || port > 65535 {
		return egressDestination{}, false
	}
	normalizedHost, err := normalizeEgressHost(host)
	if err != nil {
		return egressDestination{}, false
	}
	destination := egressDestination{host: normalizedHost, port: uint16(port)} // #nosec G115 - checked above
	return destination, self.egressRules.contains(destination)
}

func (self *gateway) listEgressRules(ctx context.Context) (interface{}, error) {
	rules, err := self.database.ListEgressRules(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"egressRules": rules,
		"meta": map[string]interface{}{
			"totalCount": len(rules),
		},
	}, nil
}

func (self *gateway) addEgressRule(ctx context.Context, host string, port string, createdBy string) error {
	normalizedHost, err := normalizeEgressHost(host)
	if err != nil {
		return err
	}
	normalizedPort, err := parseEgressPort(port)
	if err != nil {
		return err
	}
	isAdded, err := self.database.AddEgressRule(ctx, normalizedHost, normalizedPort, createdBy)
	if err != nil {
		return err
	}
	if isAdded {
		log.Noticef("egress rule added by %q: %s", createdBy, net.JoinHostPort(normalizedHost, port))
	}
	// other nodes pick the change up on their next refresh
	return self.refreshEgressRules(ctx)
}

func (self *gateway) deleteEgressRule(ctx context.Context, host string, port string, deletedBy string) error {
	normalizedHost, err := normalizeEgressHost(host)
	if err != nil {
		return err
	}
	normalizedPort, err := parseEgressPort(port)
	if err != nil {
		return err
	}
	isDeleted, err := self.database.DeleteEgressRule(ctx, normalizedHost, normalizedPort)
	if err != nil {
		return err
	}
	if !isDeleted {
		return ErrNotFound
	}
	log.Noticef("egress rule deleted by %q: %s", deletedBy, net.JoinHostPort(normalizedHost, port))
	return self.refreshEgressRules(ctx)
}

// handleEgressChannel dials an allowed destination from this node. The dial
// runs outside the connection's channel loop so a slow destination does not
// stall the user's other channels, and the channel is only confirmed once
// the destination answered, so a socks client sees a failed connect as one.
func (self *connection) handleEgressChannel(newChannel ssh.NewChannel, data *tunnelData, destination egressDestination) (bool, ssh.RejectionReason, string, error) {
	address := net.JoinHostPort(destination.host, strconv.Itoa(int(destination.port)))

	self.waitGroup.Add(1)
	go func() {
		defer deferutil.Recover()
		defer self.waitGroup.Done()

		// abandon the dial when the connection closes, close() waits for us
		dialContext, cancel := context.WithTimeout(context.Background(), egressDialTimeout)
		defer cancel()
		go func() {
			defer deferutil.Recover()
			select {
			case <-self.done:
				cancel()
			case <-dialContext.Done():
			}
		}()

		dialer := &net.Dialer{}
		socket, err := dialer.DialContext(dialContext, "tcp", address)
		if err != nil {
			log.Warningf("%s: failed to dial egress destination %s: %s", self, address, err)
			if err := newChannel.Reject(ssh.ConnectionFailed, "failed to connect to destination"); err != nil {
				log.Warningf("%s: failed to reject egress channel: %s", self, err)
			}
			return
		}
		closeSocket := sync.OnceFunc(func() {
			if err := socket.Close(); err != nil {
				log.Warningf("%s: failed to close egress connection to %s: %s", self, address, err)
			}
		})
		defer closeSocket()

		channel, requests, err := newChannel.Accept()
		if err != nil {
			log.Errorf("%s: failed to accept egress channel: %s", self, err)
			return
		}

		thisTunnel := newTunnel(self, channel, newChannel.ChannelType(), newChannel.ExtraData(), map[string]interface{}{
			"origin": data.OriginAddress,
			"egress": map[string]interface{}{
				"host":    destination.host,
				"port":    destination.port,
				"address": socket.RemoteAddr().String(),
			},
		})
		self.waitGroup.Add(1)
		go func() {
			defer deferutil.Recover()
			defer self.waitGroup.Done()
			thisTunnel.handleRequests(requests)
			// the channel is gone, possibly with its connection: unblock a
			// copy still waiting on an idle destination
			closeSocket()
		}()
		defer thisTunnel.close()

		bridgeHalfClose(socket, channel)
	}()
	return true, 0, "", nil
}

type halfCloser interface {
	io.ReadWriter
	CloseWrite() error
}

// bridgeHalfClose copies both ways and passes an end of stream on to the
// other side instead of tearing the tunnel down, so a client that half-closes
// after its request still receives the reply
func bridgeHalfClose(socket net.Conn, channel ssh.Channel) {
	tcpSocket, ok := socket.(halfCloser)
	if !ok {
		bridgeHalfClose(socket, channel)
		return
	}
	var waitGroup sync.WaitGroup
	waitGroup.Add(2)
	go func() {
		defer deferutil.Recover()
		defer waitGroup.Done()
		_, _ = io.Copy(tcpSocket, channel)
		_ = tcpSocket.CloseWrite()
	}()
	go func() {
		defer deferutil.Recover()
		defer waitGroup.Done()
		_, _ = io.Copy(channel, tcpSocket)
		_ = channel.CloseWrite()
	}()
	waitGroup.Wait()
}
