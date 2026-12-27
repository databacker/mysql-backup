package test

import (
	"context"
	"encoding/json"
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
	destinationServer, destination := restoreDestination(t, dc)
	for _, mode := range []string{"flags", "environment", "config", "config-override", "pre-failure", "post-failure"} {
		t.Run("restore-"+mode, func(t *testing.T) {
			resetRestoreDestination(t, destination)
			work := t.TempDir()
			pre, post, events := restoreCLIHooks(t, work, destinationServer.id, mode)
			connection := []string{"--server=127.0.0.1", fmt.Sprintf("--port=%d", destinationServer.port), "--user=" + mysqlRootUser, "--pass=" + mysqlRootPass}
			restoreArgs := append([]string{"restore", "cli.tgz"}, connection...)
			env := cleanCLIEnvironment()
			switch mode {
			case "environment":
				restoreArgs = []string{"restore", "cli.tgz"}
				env = append(env, "DB_SERVER=127.0.0.1", fmt.Sprintf("DB_PORT=%d", destinationServer.port), "DB_USER="+mysqlRootUser, "DB_PASS="+mysqlRootPass, "DB_RESTORE_TARGET="+dir, "DB_RESTORE_PRE_RESTORE_SCRIPTS="+pre, "DB_RESTORE_POST_RESTORE_SCRIPTS="+post)
			case "config", "config-override":
				cfg := map[string]any{
					"version": "config.databack.io/v1", "kind": "local",
					"spec": map[string]any{
						"database": map[string]any{"server": "127.0.0.1", "port": destinationServer.port, "credentials": map[string]string{"username": mysqlRootUser, "password": mysqlRootPass}},
						"restore":  map[string]string{"preRestore": pre, "postRestore": post},
						"targets":  map[string]any{"local": map[string]string{"type": "file", "url": dir}},
					},
				}
				data, err := json.Marshal(cfg)
				require.NoError(t, err)
				configFile := filepath.Join(work, "config.json")
				require.NoError(t, os.WriteFile(configFile, data, 0600))
				target := "config://local"
				restoreArgs = []string{"restore", "cli.tgz", "--config-file=" + configFile, "--target=" + target}
				// Prove explicit flags beat config hook paths.
				if mode == "config-override" {
					spec := cfg["spec"].(map[string]any)
					spec["restore"] = map[string]string{"preRestore": "/not/a/real/path", "postRestore": "/not/a/real/path"}
					data, err = json.Marshal(cfg)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(configFile, data, 0600))
					restoreArgs = append(restoreArgs, "--pre-restore-scripts="+pre, "--post-restore-scripts="+post)
				}
			default:
				restoreArgs = append(restoreArgs, "--target="+dir, "--pre-restore-scripts="+pre, "--post-restore-scripts="+post)
			}
			command := exec.CommandContext(ctx, binary, restoreArgs...)
			command.Env = env
			output, err := command.CombinedOutput()
			if strings.HasSuffix(mode, "failure") {
				require.Error(t, err, "restore should fail: %s", output)
			} else {
				require.NoError(t, err, "CLI restore: %s", output)
			}
			content, readErr := os.ReadFile(events)
			require.NoError(t, readErr)
			// Hooks receive the resolved file URL, including for config://.
			expectedTarget := "file://" + dir
			require.Contains(t, string(content), "pre:0:"+expectedTarget+"\n")
			if mode == "pre-failure" {
				require.Empty(t, schemaNames(t, destination))
				require.NotContains(t, string(content), "post:")
				return
			}
			db, dbErr := destination.MySQL()
			require.NoError(t, dbErr)
			require.Equal(t, [][]string{{"1", "bytes:4a6f686e"}, {"2", "bytes:4a696c6c"}, {"3", "bytes:53616d"}, {"4", "bytes:5361726168"}}, querySnapshot(t, db, "SELECT id,name FROM tester.t1 ORDER BY id"))
			require.Equal(t, "pre:0:"+expectedTarget+"\npost:4:"+expectedTarget+"\n", string(content))
		})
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

// Native SQL queries in hooks prove that pre runs before SQL execution and post
// sees restored rows. Docker is already a prerequisite for this suite.
func restoreCLIHooks(t *testing.T, base, cid, mode string) (string, string, string) {
	t.Helper()
	events := filepath.Join(base, "events")
	dirs := []string{filepath.Join(base, "pre"), filepath.Join(base, "post")}
	queries := []string{"SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME='tester'", "SELECT COUNT(*) FROM tester.t1"}
	for i, phase := range []string{"pre", "post"} {
		require.NoError(t, os.Mkdir(dirs[i], 0700))
		script := fmt.Sprintf("#!/bin/sh\nset -eu\ncount=$(docker exec %s mysql -uroot -p%s -N -e %q)\nprintf '%s:%%s:%%s\\n' \"$count\" \"$DB_RESTORE_TARGET\" >> %q\n", cid, mysqlRootPass, queries[i], phase, events)
		if mode == phase+"-failure" {
			script += "exit 9\n"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dirs[i], "hook.sh"), []byte(script), 0700))
	}
	return dirs[0], dirs[1], events
}
