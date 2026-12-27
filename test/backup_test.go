package test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/databacker/mysql-backup/pkg/compression"
	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/stretchr/testify/require"
)

func TestIntegrationBackup(t *testing.T) {
	CheckSkipIntegration(t, t.Name())
	t.Parallel()
	dc := newDockerContext(t)
	fixture := newBackupFixture(t, dc)
	for _, tc := range []struct {
		name                  string
		reference             string
		compact, skipExtended bool
		pattern               string
	}{
		{name: "full", reference: "full"},
		{name: "compact", reference: "compact", compact: true},
		{name: "skip-extended-insert", reference: "skip-extended", skipExtended: true},
		{name: "pattern", reference: "full", pattern: "backup-{{ .Sequence }}-{{ .Subsequence }}.tgz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runBackupCase(t, testOptions{
				target: "/backups/", base: fixture.base, mysql: fixture.mysql,
				backupData: fixture.dumps[tc.reference], checkCommand: checkDumpTest,
				dumpOptions: core.DumpOptions{
					Compressor: &compression.GzipCompressor{}, Triggers: true, Routines: true,
					Compact: tc.compact, SkipExtendedInsert: tc.skipExtended, FilenamePattern: tc.pattern,
				},
			})
		})
	}
	t.Run("targets", func(t *testing.T) {
		// Resolve services inside each selected case; -run can select file tests
		// without starting SMB or even binding an S3 HTTP listener.
		var smb containerPort
		for _, target := range []string{
			"/backups/", "file:///backups/", "smb://smb/noauth/",
			"smb://user:pass@smb/auth", "smb://CONF;user:pass@smb/auth",
			"s3://mybucket/", "file:///backups/ file:///backups/",
		} {
			t.Run(target, func(t *testing.T) {
				opts := testOptions{
					target: target, base: fixture.base, mysql: fixture.mysql,
					backupData: fixture.dumps["full"], checkCommand: checkDumpTest,
					dumpOptions: core.DumpOptions{Compressor: &compression.GzipCompressor{}, Triggers: true, Routines: true},
				}
				if strings.HasPrefix(target, "smb:") {
					if smb.id == "" {
						require.NoError(t, dc.makeSMB(smbImage))
						cid, port, err := dc.startSMBContainer(smbImage, "smb", fixture.base)
						require.NoError(t, err)
						require.NoError(t, waitForSMB(dc.ctx, port))
						smb = containerPort{name: "smb", id: cid, port: port}
					}
					opts.smb = smb
				}
				if strings.HasPrefix(target, "s3:") {
					backend := s3mem.New()
					require.NoError(t, backend.CreateBucket(bucketName))
					server := httptest.NewServer(gofakes3.New(backend).Server())
					t.Cleanup(server.Close)
					opts.s3, opts.s3backend = server.URL, backend
				}
				runBackupCase(t, opts)
			})
		}
	})
}
