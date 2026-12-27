package test

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/databacker/mysql-backup/pkg/storage"
	"github.com/databacker/mysql-backup/pkg/storage/credentials"
	gliderssh "github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// A local SSH fixture serves one immutable archive using the native SCP wire
// protocol. This loopback-only fixture permits SSH without client authentication;
// authentication is covered by pkg/storage/scp tests. No global SSH_HOME or
// known_hosts modifications are needed.
func restoreSCPStorage(t *testing.T, archive string) storage.Storage {
	t.Helper()
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &gliderssh.Server{
		HostSigners: []gliderssh.Signer{signer},
		IdleTimeout: 5 * time.Second,
		Handler: func(session gliderssh.Session) {
			command := session.Command()
			if len(command) < 2 || command[0] != "scp" || !strings.Contains(command[1], "f") {
				_ = session.Exit(1)
				return
			}
			var ack [1]byte
			if _, err := io.ReadFull(session, ack[:]); err != nil || ack[0] != 0 {
				return
			}
			if _, err := fmt.Fprintf(session, "C0600 %d backup.tgz\n", len(data)); err != nil {
				return
			}
			if _, err := io.ReadFull(session, ack[:]); err != nil || ack[0] != 0 {
				return
			}
			if _, err := session.Write(data); err != nil {
				return
			}
			if _, err := session.Write([]byte{0}); err != nil {
				return
			}
			if _, err := io.ReadFull(session, ack[:]); err != nil {
				return
			}
			_ = session.Exit(0)
		},
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close(); <-done })
	store, err := storage.ParseURL("scp://restore@"+listener.Addr().String(), credentials.Creds{SSH: credentials.SSHCreds{AcceptNewHostKey: true}})
	require.NoError(t, err)
	return store
}
