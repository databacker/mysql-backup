package test

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

//go:embed testdata/seed.sql
var seedSQL string

type backupFixture struct {
	base  string
	mysql containerPort
	dumps map[string][]byte
}

func newBackupFixture(t *testing.T, dc *dockerContext) backupFixture {
	t.Helper()
	base := t.TempDir()
	// SMB's anonymous account needs to traverse the mount root, not its host parents.
	require.NoError(t, os.Chmod(base, 0777))
	server, err := startDatabase(dc, base, mysqlImage, "mysql-backup")
	require.NoError(t, err)
	require.NoError(t, dc.waitForDatabase(server, mysqlRootUser, mysqlRootPass))
	require.NoError(t, dc.grantFixturePrivileges(server.id))
	references := map[string][]string{
		filepath.Join(base, "full.sql"):          nil,
		filepath.Join(base, "compact.sql"):       {"--compact"},
		filepath.Join(base, "skip-extended.sql"): {"--skip-extended-insert"},
	}
	require.NoError(t, dc.createBackupFiles(server.id, mysqlUser, mysqlPass, references))
	fixture := backupFixture{base: base, mysql: server, dumps: make(map[string][]byte)}
	for _, name := range []string{"full", "compact", "skip-extended"} {
		data, err := os.ReadFile(filepath.Join(base, name+".sql"))
		require.NoError(t, err)
		fixture.dumps[name] = data
	}
	return fixture
}

func (d *dockerContext) createBackupFiles(mysqlCID, mysqlUser, mysqlPass string, outfilesToCommands map[string][]string) error {
	ctx := d.ctx

	// Create and populate the table
	mysqlCreateCmd := []string{"mysql", "-hlocalhost", "--protocol=tcp", fmt.Sprintf("-u%s", mysqlUser), fmt.Sprintf("-p%s", mysqlPass), "-e", seedSQL}
	_, stderr, exitCode, err := d.execInContainer(ctx, mysqlCID, mysqlCreateCmd)
	if err != nil {
		return fmt.Errorf("failed to attach to exec: %w", err)
	}

	if exitCode != 0 {
		return fmt.Errorf("failed to create table: %s", string(stderr))
	}

	// Native dumps are a formatting oracle independent of our SQL generator.
	for outfile, cmdOpts := range outfilesToCommands {
		cmd := []string{"mysqldump", "-hlocalhost", "--protocol=tcp", "--complete-insert", "-u" + mysqlUser, "-p" + mysqlPass, "--databases", "--triggers", "--routines"}
		cmd = append(cmd, cmdOpts...)
		cmd = append(cmd, "tester")
		stdout, stderr, code, err := d.execInContainer(ctx, mysqlCID, cmd)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("mysqldump exit %d: %s", code, stderr)
		}
		if err := os.WriteFile(outfile, stdout, 0600); err != nil {
			return err
		}
	}

	return err
}
