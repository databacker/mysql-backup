package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/databacker/mysql-backup/pkg/storage"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type interruptedRestoreStorage struct {
	storage.Storage
	paths chan string
}

func (s interruptedRestoreStorage) URL() string { return "file:///test" }
func (s interruptedRestoreStorage) Pull(_ context.Context, _, target string, _ *log.Entry) (int64, error) {
	s.paths <- target
	if err := os.WriteFile(target, []byte("partial download"), 0600); err != nil {
		return 0, err
	}
	return 16, errors.New("download interrupted")
}

func TestRestoreCleansIndependentWorkspacesOnPullFailure(t *testing.T) {
	paths := make(chan string, 2)
	store := interruptedRestoreStorage{paths: paths}
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			errs <- (&Executor{Logger: log.New()}).Restore(context.Background(), RestoreOptions{Target: store, TargetFile: "test.tgz"})
		}()
	}
	workers.Wait()
	close(paths)
	close(errs)
	for err := range errs {
		require.ErrorContains(t, err, "download interrupted")
	}
	dirs := make(map[string]bool)
	for file := range paths {
		dir := filepath.Dir(file)
		dirs[dir] = true
		_, err := os.Stat(dir)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	require.Len(t, dirs, 2, "concurrent restores must not share download paths")
}
