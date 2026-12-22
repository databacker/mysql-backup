package cmd

import (
	"io"
	"net/url"
	"reflect"
	"testing"

	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/databacker/mysql-backup/pkg/storage/scp"
	"github.com/stretchr/testify/mock"
)

func TestSCPAcceptNewFlagAndEnv(t *testing.T) {
	targetStr := "scp://127.0.0.1:22/backups"
	targetURL, err := url.Parse(targetStr)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name          string
		envVal        string
		extraArgs     []string
		wantAcceptNew bool
	}{
		{
			name:          "default rejects unknown host keys",
			wantAcceptNew: false,
		},
		{
			name:          "cli flag enables accept-new",
			extraArgs:     []string{"--scp-accept-new"},
			wantAcceptNew: true,
		},
		{
			name:          "env var enables accept-new",
			envVal:        "true",
			wantAcceptNew: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCP_ACCEPT_NEW", tc.envVal)

			expectedTarget := scp.New(*targetURL, scp.WithAcceptNewHostKey(tc.wantAcceptNew))

			m := newMockExecs()
			m.On("Restore", mock.MatchedBy(func(opts core.RestoreOptions) bool {
				return reflect.DeepEqual(opts.Target, expectedTarget)
			})).Return(nil)

			root, err := rootCmd(m)
			if err != nil {
				t.Fatal(err)
			}
			root.SetOutput(io.Discard)
			args := append([]string{"restore", "--server", "abc", "--target", targetStr, "dump.tgz"}, tc.extraArgs...)
			root.SetArgs(args)

			if err := root.Execute(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			m.AssertExpectations(t)
		})
	}
}
