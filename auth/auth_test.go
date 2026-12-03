package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ziyan/gatewaysshd/db"
)

func newTestAuthenticator() *authenticator {
	return &authenticator{
		settings:  &Settings{},
		userFlags: make(map[string]userFlags),
	}
}

func TestUserFlagsHitAndRevoke(t *testing.T) {
	authenticator := newTestAuthenticator()

	if _, ok := authenticator.getUserFlags("alice"); ok {
		t.Fatal("expected miss on empty cache")
	}

	authenticator.putUserFlags("alice", &db.User{Administrator: true})
	flags, ok := authenticator.getUserFlags("alice")
	if !ok || !flags.administrator || flags.disabled {
		t.Fatalf("expected administrator hit, got %+v %v", flags, ok)
	}

	// a kick revokes the flags so the next login re-reads the database
	authenticator.revokeUserFlags("alice")
	if _, ok := authenticator.getUserFlags("alice"); ok {
		t.Fatal("expected miss after revocation")
	}
}

func TestUserFlagsExpireAndAreDeleted(t *testing.T) {
	authenticator := newTestAuthenticator()
	authenticator.putUserFlags("alice", &db.User{Disabled: true})

	// age the entry past its expiry
	flags := authenticator.userFlags["alice"]
	flags.expiresAt = time.Now().Add(-time.Second)
	authenticator.userFlags["alice"] = flags

	if _, ok := authenticator.getUserFlags("alice"); ok {
		t.Fatal("expected expired entry to miss")
	}
	if _, ok := authenticator.userFlags["alice"]; ok {
		t.Fatal("expected expired entry to be deleted on read")
	}
}

func TestUserFlagsBoundsItsSize(t *testing.T) {
	authenticator := newTestAuthenticator()

	// filling with expired entries only evicts them on overflow
	for index := range userFlagsMaxEntries {
		userId := fmt.Sprintf("user%d", index)
		authenticator.putUserFlags(userId, &db.User{})
		flags := authenticator.userFlags[userId]
		flags.expiresAt = time.Now().Add(-time.Second)
		authenticator.userFlags[userId] = flags
	}
	authenticator.putUserFlags("alice", &db.User{})
	if len(authenticator.userFlags) != 1 {
		t.Fatalf("expected expired entries to be evicted, got %d", len(authenticator.userFlags))
	}

	// filling with fresh entries resets the cache wholesale on overflow
	for index := range userFlagsMaxEntries {
		authenticator.putUserFlags(fmt.Sprintf("user%d", index), &db.User{})
	}
	authenticator.putUserFlags("bob", &db.User{})
	if len(authenticator.userFlags) > userFlagsMaxEntries {
		t.Fatalf("expected the cache to stay bounded, got %d", len(authenticator.userFlags))
	}
	if _, ok := authenticator.getUserFlags("bob"); !ok {
		t.Fatal("expected the newest entry to survive")
	}
}

// testConnMetadata is the part of a connection the authenticator looks at.
type testConnMetadata struct {
	user string
}

func (self *testConnMetadata) User() string          { return self.user }
func (self *testConnMetadata) SessionID() []byte     { return nil }
func (self *testConnMetadata) ClientVersion() []byte { return nil }
func (self *testConnMetadata) ServerVersion() []byte { return nil }
func (self *testConnMetadata) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2222}
}
func (self *testConnMetadata) LocalAddr() net.Addr { return &net.TCPAddr{} }

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("making signer: %v", err)
	}
	return signer
}

// newTestCertificate signs a user certificate for a fresh key.
func newTestCertificate(t *testing.T, authority ssh.Signer, keyId string, principals []string) *ssh.Certificate {
	t.Helper()
	certificate := &ssh.Certificate{
		Key:             newTestSigner(t).PublicKey(),
		CertType:        ssh.UserCert,
		KeyId:           keyId,
		ValidPrincipals: principals,
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := certificate.SignCert(rand.Reader, authority); err != nil {
		t.Fatalf("signing certificate: %v", err)
	}
	return certificate
}

// A certificate that lists no principals, and the authority that signed it.
// ssh-keygen issues one when it is run without -n. The library refuses to sign
// one, so this pair was made once with ssh-keygen and is valid forever.
const (
	testPrincipallessAuthority   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAIBs+z8HpNqaox28yw80Qv3q3hRwgkDNfy9pF+J5ImE"
	testPrincipallessCertificate = "ssh-ed25519-cert-v01@openssh.com AAAAIHNzaC1lZDI1NTE5LWNlcnQtdjAxQG9wZW5zc2guY29tAAAAINp1CCdZBBxNB3qQDmImfkE3Tw2JpKVGN6hwzLzk4jHQAAAAIMTWcO8lxcyqr7lh5blBRDY/s+MBdspTQUZMcXJenGSCAAAAAAAAAAAAAAABAAAABmhvbGRlcgAAAAAAAAAAAAAAAP//////////AAAAAAAAAIIAAAAVcGVybWl0LVgxMS1mb3J3YXJkaW5nAAAAAAAAABdwZXJtaXQtYWdlbnQtZm9yd2FyZGluZwAAAAAAAAAWcGVybWl0LXBvcnQtZm9yd2FyZGluZwAAAAAAAAAKcGVybWl0LXB0eQAAAAAAAAAOcGVybWl0LXVzZXItcmMAAAAAAAAAAAAAADMAAAALc3NoLWVkMjU1MTkAAAAgAgGz7Pwek2pqjHbzLDzRC/ereFHCCQM1/L2kX4nkiYQAAABTAAAAC3NzaC1lZDI1NTE5AAAAQATxx5gCJ0FKgfC4YMZOQFz3sBXIgzbYaSvTAVryovI+oLtGKzwfQFV4ZybyxcCV0Xu9+baPal+QhsG9w9AIQw8="
)

func parseTestPublicKey(t *testing.T, line string) ssh.PublicKey {
	t.Helper()
	publicKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatalf("parsing %.40s: %v", line, err)
	}
	return publicKey
}

// A certificate is only good for the names it lists. One that lists none is
// good for nobody: accepting it would let its holder pick any username, an
// administrator's included.
func TestAuthenticateRejectsACertificateWithoutTheUserAsPrincipal(t *testing.T) {
	authority := newTestSigner(t)
	authenticator := newTestAuthenticator()
	authenticator.settings.CAPublicKeys = []ssh.PublicKey{
		authority.PublicKey(),
		parseTestPublicKey(t, testPrincipallessAuthority),
	}

	tests := []struct {
		name        string
		certificate ssh.PublicKey
	}{
		{"noPrincipals", parseTestPublicKey(t, testPrincipallessCertificate)},
		{"otherPrincipal", newTestCertificate(t, authority, "alice", []string{"bob"})},
	}
	for _, test := range tests {
		permissions, err := authenticator.authenticate(&testConnMetadata{user: "alice"}, test.certificate)
		if err == nil {
			t.Errorf("%s: authenticate() accepted the certificate, permissions = %+v", test.name, permissions)
		}
	}
}

func TestAuthenticatePeerRequiresThePeerPrincipal(t *testing.T) {
	authority := newTestSigner(t)
	authenticator := newTestAuthenticator()
	authenticator.settings.PeerCAPublicKeys = []ssh.PublicKey{
		authority.PublicKey(),
		parseTestPublicKey(t, testPrincipallessAuthority),
	}

	tests := []struct {
		name          string
		certificate   ssh.PublicKey
		isErrorWanted bool
	}{
		{"peerPrincipal", newTestCertificate(t, authority, "node-1", []string{PeerUser}), false},
		{"noPrincipals", parseTestPublicKey(t, testPrincipallessCertificate), true},
		{"otherPrincipal", newTestCertificate(t, authority, "node-1", []string{"alice"}), true},
	}
	for _, test := range tests {
		permissions, err := authenticator.authenticate(&testConnMetadata{user: PeerUser}, test.certificate)
		if (err != nil) != test.isErrorWanted {
			t.Errorf("%s: authenticate() error = %v, isErrorWanted %v", test.name, err, test.isErrorWanted)
			continue
		}
		if err == nil && permissions.Extensions["identity"] != "node-1" {
			t.Errorf("%s: identity = %q, want node-1", test.name, permissions.Extensions["identity"])
		}
	}
}
