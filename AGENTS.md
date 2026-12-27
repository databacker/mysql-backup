# Working in this repository

Go CLI and container image for backing up, restoring, and pruning backups of MySQL-compatible databases. Use the Go version in `go.mod`; CI uses it too.

## Where to look

- `main.go` → `cmd/`: Cobra commands, Viper flags/environment binding, runtime setup, and credential maintenance. Start with `cmd/root.go`; shared flags are in `cmd/flags.go`.
- `pkg/core/`: dump/restore/prune orchestration, scheduling, hooks, and options. CLI tests inject the `cmd.execs` interface.
- `pkg/database/`: database connections and SQL dump/restore; `pkg/database/mysql/` implements SQL generation and templates.
- `pkg/storage/`: target parsing and file/S3/SMB/SCP implementations; `pkg/archive`, `pkg/compression`, and `pkg/encrypt` handle backup packaging.
- `pkg/config/`, `pkg/remote/`, `pkg/identity/`: config resolution, remote fetching/signing, and engine identity. Config schema types come from the external `github.com/databacker/api/go/api` dependency, not local generated code.
- `docs/` and `examples/`: user behavior and configuration examples. `Dockerfile` and `entrypoint` define container behavior. `dist/` and `tmp/` are ignored output directories.

## Build and verify

Run commands from the repository root:

```sh
go build -o dist/mysql-backup .
go test ./cmd ./pkg/...          # package/unit tests
go test ./pkg/core -run TestName # focused test; substitute package/name
make vet                        # go vet --tags=integration ./...
make integration_test           # Docker required; 20-minute timeout
```

`make unit_test` runs `go test -v ./...`; integration tests skip unless `TEST_INTEGRATION` is enabled. `make test` includes both unit and integration tests. CI also runs golangci-lint.

Integration tests in `test/` launch database and storage containers and require image pulls and host bind mounts. The actual gate is `TEST_INTEGRATION=true`, not the `integration` build tag described in `test/README.md`. `docs/contributing.md` also contains obsolete test instructions. Prefer the Makefile and current test code. Avoid `keepcontainers`: its teardown implementation currently conflicts with the default one.

## Making changes

- Follow nearby Go patterns and run `gofmt` on changed Go files. Add focused regression tests for behavior changes; shared test utilities live in `pkg/internal/test/`.
- For CLI/config changes, check flag and environment handling in `cmd/root.go`, config-file loading in `pkg/config/`, and corresponding tests. Keep affected `docs/` and examples consistent.
- For backup format or SQL changes, check dump/restore round trips and `docs/format.md`; preserve compatibility with existing backups.
- Run checks appropriate to the change and report any skipped checks or environment blockers. Documentation-only changes do not require running the Go suite.
