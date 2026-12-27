package test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSMBReadinessRejectsBareTCPPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	var attempts atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			attempts.Add(1)
			_ = conn.Close() // Like Docker forwarding to a service that is not ready.
		}
	}()
	defer func() { _ = listener.Close(); <-done }()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err = waitForSMB(ctx, listener.Addr().(*net.TCPAddr).Port)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "last probe:")
	require.Greater(t, attempts.Load(), int32(1), "readiness should retry transient protocol failures")
}
