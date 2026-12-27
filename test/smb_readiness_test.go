package test

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/google/uuid"
)

// Docker's published port may accept TCP before Samba can serve SMB requests.
// Probe all tested identities/shares; retry only setup, never the backup itself.
func waitForSMB(parent context.Context, port int) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	for _, identity := range []struct{ share, user, password, domain string }{
		{share: "noauth"},
		{share: "auth", user: "user", password: "pass"},
		{share: "auth", user: "user", password: "pass", domain: "CONF"},
	} {
		for {
			err := probeSMB(ctx, port, identity.share, identity.user, identity.password, identity.domain)
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("SMB readiness for share %q (domain %q, user %q): %w; last probe: %v", identity.share, identity.domain, identity.user, ctx.Err(), err)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return nil
}

func probeSMB(parent context.Context, port int, share, user, password, domain string) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	dialer := smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: user, Password: password, Domain: domain}}
	session, err := dialer.DialContext(ctx, conn)
	if err != nil {
		return fmt.Errorf("negotiate/authenticate: %w", err)
	}
	defer func() { _ = session.Logoff() }()
	fs, err := session.WithContext(ctx).Mount(share)
	if err != nil {
		return fmt.Errorf("mount: %w", err)
	}
	defer func() { _ = fs.Umount() }()
	name := ".readiness-" + uuid.NewString()
	if err := fs.WriteFile(name, []byte("ready"), 0600); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := fs.Remove(name); err != nil {
		return fmt.Errorf("remove: %w", err)
	}
	return nil
}
