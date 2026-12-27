package test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Exercise the real binary's flag/env binding and exit behavior once; the
// larger option/transport matrix stays at Executor level for speed.
func TestIntegrationCLI(t *testing.T) {
	CheckSkipIntegration(t, t.Name())
	t.Parallel()
	dc := newDockerContext(t)
	fixture := newBackupFixture(t, dc)
	binary := filepath.Join(t.TempDir(), "mysql-backup")
	ctx, cancel := context.WithTimeout(dc.ctx, 3*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	build.Dir = ".."
	output, err := build.CombinedOutput()
	require.NoError(t, err, "build CLI: %s", output)
	dir := t.TempDir()
	args := []string{"dump", "--once", "--server=127.0.0.1", fmt.Sprintf("--port=%d", fixture.mysql.port), "--user=" + mysqlUser, "--pass=" + mysqlPass, "--include=tester", "--target=" + dir, "--filename-pattern=cli.tgz"}
	run := exec.CommandContext(ctx, binary, args...)
	run.Env = cleanCLIEnvironment()
	output, err = run.CombinedOutput()
	require.NoError(t, err, "CLI dump: %s", output)
	f, err := os.Open(filepath.Join(dir, "cli.tgz"))
	require.NoError(t, err)
	members, err := readBackupArchive(f)
	require.NoError(t, f.Close())
	require.NoError(t, err)
	require.Len(t, members, 1)
	for _, sql := range members {
		require.Contains(t, string(sql), "INSERT INTO `t1`")
	}
	// Invalid options must produce a non-zero process exit.
	bad := exec.CommandContext(ctx, binary, append(args, "--compression=invalid")...)
	bad.Env = cleanCLIEnvironment()
	output, err = bad.CombinedOutput()
	require.Error(t, err, "invalid CLI options unexpectedly succeeded: %s", output)
}

func cleanCLIEnvironment() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "DB_") && !strings.HasPrefix(entry, "AWS_") {
			env = append(env, entry)
		}
	}
	return env
}
