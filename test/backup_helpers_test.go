package test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/databacker/mysql-backup/pkg/core"
	"github.com/databacker/mysql-backup/pkg/database"
	"github.com/databacker/mysql-backup/pkg/storage"
	"github.com/databacker/mysql-backup/pkg/storage/credentials"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/johannesboyne/gofakes3"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

const (
	mysqlUser     = "user"
	mysqlPass     = "abcdefg"
	mysqlRootUser = "root"
	mysqlRootPass = "root"
	smbImage      = "mysqlbackup_smb_test:latest"
	mysqlImage    = "mysql:8.2.0"
	mariaImage    = "mariadb:11.8.2-noble"
	perconaImage  = "percona:8.0.42-33"
	bucketName    = "mybucket"
)

// Normalize only volatile dump headers and whitespace. SQL stays intact.
var dumpFilterRegex = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^\s*-- MySQL dump .*$`),
	regexp.MustCompile(`(?i)^\s*-- Go SQL dump .*$`),
	regexp.MustCompile(`(?i)^\s*-- Dump completed on .*`),
	regexp.MustCompile(`(?i)^\s*$`),
}

type containerPort struct {
	name string
	id   string
	port int
}

type backupTarget struct {
	s         string
	id        string
	subid     string
	localPath string
}

type testOptions struct {
	target       string
	base         string
	backupData   []byte
	mysql        containerPort
	smb          containerPort
	s3           string
	s3backend    gofakes3.Backend
	checkCommand checkCommand
	dumpOptions  core.DumpOptions
}

func (t backupTarget) String() string {
	return t.s
}
func (t backupTarget) WithPrefix(prefix string) string {
	// prepend the prefix to the path, but only to the path
	// and only if it is file scheme
	scheme := t.Scheme()
	if scheme != "file" && scheme != "" {
		return t.s
	}
	u, err := url.Parse(t.s)
	if err != nil {
		return ""
	}
	u.Path = filepath.Join(prefix, u.Path)
	return u.String()
}

func (t backupTarget) Scheme() string {
	u, err := url.Parse(t.s)
	if err != nil {
		return ""
	}
	return u.Scheme
}
func (t backupTarget) Path() string {
	u, err := url.Parse(t.s)
	if err != nil {
		return ""
	}
	return u.Path
}

// uniquely generated ID of the target. Shared across multiple targets that are part of the same
// backup set, e.g. "file:///backups/ smb://smb/path", where each sub has its own subid
func (t backupTarget) ID() string {
	return t.id
}
func (t backupTarget) LocalPath() string {
	return t.localPath
}

// backupTargetsToStorage constructs real storage implementations with explicit test credentials.
func backupTargetsToStorage(targets []backupTarget, base, s3 string) ([]storage.Storage, error) {
	var targetVals []storage.Storage
	// all targets should have the same sequence, with varying subsequence, so take any one
	for _, tgt := range targets {
		tg := tgt.WithPrefix(base)
		localPath := tgt.LocalPath()
		if err := os.MkdirAll(localPath, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create local path %s: %v", localPath, err)
		}
		store, err := storage.ParseURL(tg, credentials.Creds{AWS: credentials.AWSCreds{Endpoint: s3, Region: "us-east-1", AccessKeyID: "test-key", SecretAccessKey: "test-secret", PathStyle: true}})
		if err != nil {
			return nil, fmt.Errorf("invalid target url: %v", err)
		}
		targetVals = append(targetVals, store)

	}
	return targetVals, nil
}

// targetToTargets take a target string, which can contain multiple target URLs, and convert it to a list of backupTarget
func targetToTargets(target string, smb containerPort, base string) ([]backupTarget, error) {
	var (
		targets    = strings.Fields(target)
		allTargets []backupTarget
	)
	id := uuid.NewString()
	for i, t := range targets {
		subid := fmt.Sprintf("%02d", i)
		// parse the URL, taking any smb protocol and replacing the host:port with our local host:port
		u, err := url.Parse(t)
		if err != nil {
			return nil, err
		}

		// localPath tracks the local path that is equivalent to where the backup
		// target points.
		var localPath string
		relativePath := filepath.Join(id, subid, "data")
		subPath := filepath.Join("/backups", relativePath)
		localPath = filepath.Join(base, subPath)

		switch u.Scheme {
		case "smb":
			u.Host = fmt.Sprintf("localhost:%d", smb.port)
			u.Path = filepath.Join(u.Path, subPath)
		case "file", "":
			// explicit or implicit file
			u.Scheme = "file"
			u.Path = subPath
		case "s3":
			// The bucket is already the URL host. Path-style addressing is an
			// SDK option, not an extra bucket segment in the object prefix.
			u.Path = subPath

		default:
		}
		// Each case gets an isolated prefix while retaining the SMB share/auth URL.
		finalTarget := u.String()
		allTargets = append(allTargets, backupTarget{s: finalTarget, id: id, subid: subid, localPath: localPath})
	}
	if len(allTargets) == 0 {
		return nil, errors.New("must provide at least one target")
	}
	return allTargets, nil
}

type checkCommand func(t *testing.T, base string, validBackup []byte, s3backend gofakes3.Backend, targets []backupTarget, results core.DumpResults)

func runBackupCase(t *testing.T, opts testOptions) {
	t.Helper()
	target := opts.target
	// Cases share an immutable database fixture; each gets a unique storage prefix.
	log.Debugf("Running test for target '%s'", target)
	allTargets, err := targetToTargets(target, opts.smb, opts.base)
	if err != nil {
		t.Fatalf("failed to parse target: %v", err)
	}
	log.Debugf("Populating data for target %s", target)
	if err := populateVol(opts.base, allTargets); err != nil {
		t.Fatalf("failed to populate volume for target %s: %v", target, err)
	}
	if err := populatePrePost(opts.base, allTargets); err != nil {
		t.Fatalf("failed to populate pre-post for target %s: %v", target, err)
	}
	log.Debugf("Running backup for target %s", target)
	opts.dumpOptions.DBConn = &database.Connection{
		User: mysqlUser,
		Pass: mysqlPass,
		Host: "localhost",
		Port: opts.mysql.port,
	}
	db, err := opts.dumpOptions.DBConn.MySQL()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// take []backupTarget and convert to []storage.Storage that can be passed to DumpOptions
	targetVals, err := backupTargetsToStorage(allTargets, opts.base, opts.s3)
	if err != nil {
		t.Fatalf("failed to convert backup targets to storage: %v", err)
	}

	id := allTargets[0].ID()

	opts.dumpOptions.Targets = targetVals
	opts.dumpOptions.PreBackupScripts = filepath.Join(opts.base, "backups", id, "pre-backup")
	opts.dumpOptions.PostBackupScripts = filepath.Join(opts.base, "backups", id, "post-backup")

	executor := &core.Executor{Logger: log.New()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	results, err := executor.Dump(ctx, opts.dumpOptions)
	require.NoError(t, err)

	// check that the filename matches the pattern
	require.Len(t, results.Uploads, len(targetVals))
	for i, upload := range results.Uploads {
		expected, err := core.ProcessFilenamePattern(opts.dumpOptions.FilenamePattern, results.Time, results.Timestamp, opts.dumpOptions.Compressor.Extension())
		if err != nil {
			t.Fatalf("failed to process filename pattern: %v", err)
		}
		clean := opts.dumpOptions.Targets[i].Clean(expected)
		if upload.Filename != clean {
			t.Fatalf("filename %s does not match expected %s", upload.Filename, clean)
		}
	}

	opts.checkCommand(t, opts.base, opts.backupData, opts.s3backend, allTargets, results)
}

func checkDumpTest(t *testing.T, base string, expected []byte, s3backend gofakes3.Backend, targets []backupTarget, results core.DumpResults) {
	// all of it is in the volume we created, so check from there
	var backupDataReader io.ReadCloser
	// we might have multiple targets
	for i, target := range targets {
		// check that the expected backups are in the right place
		var (
			id                = target.ID()
			scheme            = target.Scheme()
			postBackupOutFile = fmt.Sprintf("%s/backups/%s/post-backup/post-backup.txt", base, id)
			preBackupOutFile  = fmt.Sprintf("%s/backups/%s/pre-backup/pre-backup.txt", base, id)
		)
		// postBackup and preBackup are only once for a set of targets
		if i == 0 {
			msg := fmt.Sprintf("%s %s post-backup", id, target.String())
			if _, err := os.Stat(postBackupOutFile); err != nil {
				t.Errorf("%s script didn't run, output file doesn't exist", msg)
			}
			_ = os.RemoveAll(postBackupOutFile)

			msg = fmt.Sprintf("%s %s pre-backup", id, target.String())
			if _, err := os.Stat(preBackupOutFile); err != nil {
				t.Errorf("%s script didn't run, output file doesn't exist", msg)
			}
			_ = os.RemoveAll(preBackupOutFile)
		}
		p := target.Path()
		if p == "" {
			t.Fatalf("target %s has no path", target.String())
			return
		}

		targetFilename := results.Uploads[i].Filename

		switch scheme {
		case "s3":
			// Object keys are relative to the bucket, with no leading slash.
			p = strings.TrimPrefix(p, "/")
			p = filepath.Join(p, targetFilename)
			obj, err := s3backend.GetObject(bucketName, p, nil)
			if err != nil {
				t.Fatalf("failed to get backup object %s from s3: %v", p, err)
				return
			}
			backupDataReader = obj.Contents
		default:
			var err error
			bdir := target.LocalPath()
			backupFile := filepath.Join(bdir, targetFilename)
			backupDataReader, err = os.Open(backupFile)
			if err != nil {
				t.Fatalf("failed to read backup file %s: %v", backupFile, err)
				return
			}
		}

		members, err := readBackupArchive(backupDataReader)
		require.NoError(t, backupDataReader.Close())
		require.NoError(t, err, "read backup for %s", id)
		// The fixture contains exactly one database; reject missing/extra members.
		require.Len(t, members, 1)
		name := fmt.Sprintf("tester_%s.sql", results.Timestamp)
		actual, ok := members[name]
		require.True(t, ok, "missing SQL member %s", name)
		filteredExpected, err := filterLines(bytes.NewReader(expected))
		require.NoError(t, err)
		filteredActual, err := filterLines(bytes.NewReader(actual))
		require.NoError(t, err)
		assert.Equal(t, string(filteredExpected), string(filteredActual), "%s SQL contents differ", id)
	}
}

// Read every member and consume the gzip trailer so truncation/checksum errors
// cannot hide behind a successful read of the first SQL file.
func readBackupArchive(r io.Reader) (map[string][]byte, error) {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	members := make(map[string][]byte)
	tr := tar.NewReader(gr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("unexpected archive member %q (type %d)", h.Name, h.Typeflag)
		}
		if _, ok := members[h.Name]; ok {
			return nil, fmt.Errorf("duplicate archive member %q", h.Name)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		members[h.Name] = data
	}
	if _, err := io.Copy(io.Discard, gr); err != nil {
		return nil, err
	}
	return members, nil
}

// ReadString handles extended inserts larger than Scanner's default limit.
func filterLines(r io.Reader) ([]byte, error) {
	reader := bufio.NewReader(r)
	var out bytes.Buffer
	for {
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		if len(line) > 0 {
			line = strings.TrimSuffix(line, "\n")
			use := true
			for _, filter := range dumpFilterRegex {
				if filter.MatchString(line) {
					use = false
					break
				}
			}
			if use {
				out.WriteString(line)
				out.WriteByte('\n')
			}
		}
		if err == io.EOF {
			return out.Bytes(), nil
		}
	}
}

func populateVol(base string, targets []backupTarget) (err error) {
	for _, target := range targets {
		dataDir := target.LocalPath()
		if err := os.MkdirAll(dataDir, 0777); err != nil {
			return err
		}
		if target.Scheme() == "smb" {
			for dir := dataDir; dir != base && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
				if err := os.Chmod(dir, 0777); err != nil {
					return err
				}
			}
		}
		if err := os.WriteFile(filepath.Join(dataDir, "list"), []byte(fmt.Sprintf("target: %s\n", target)), 0666); err != nil {
			return err
		}
	}
	return
}

func populatePrePost(base string, targets []backupTarget) (err error) {
	// Create a test script for the post backup processing test
	if len(targets) == 0 {
		return fmt.Errorf("no targets specified")
	}
	id := targets[0].ID()
	workdir := filepath.Join(base, "backups", id)
	for _, dir := range []string{"pre-backup", "post-backup"} {
		if err := os.MkdirAll(filepath.Join(workdir, dir), 0777); err != nil {
			return err
		}
		if err := os.WriteFile(
			filepath.Join(workdir, dir, "test.sh"),
			[]byte(fmt.Sprintf("#!/bin/bash\ntouch %s.txt", filepath.Join(workdir, dir, dir))),
			0777); err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(workdir, dir, "test.sh"), 0755); err != nil {
			return err
		}
	}

	return nil
}
