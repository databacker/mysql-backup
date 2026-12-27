# Integration tests

Run from the repository root with Go (see `go.mod`) and a running Docker daemon:

```sh
make unit_test          # Docker tests skip; harness regression tests still run
make integration_test   # enables TEST_INTEGRATION, disables caching, 20m timeout
make test               # both
```

The Go Docker client uses `DOCKER_HOST`, not the Docker CLI's selected context. If Docker Desktop is available through a non-default socket, set the endpoint before running:

```sh
export DOCKER_HOST="$(docker context inspect --format '{{.Endpoints.docker.Host}}')"
```

The Docker daemon must be local and able to bind-mount the host's temporary directories. The pinned Percona fixture is amd64-only and requires Docker emulation on ARM hosts. Tests pull database images and build the SMB fixture image. Published ports bind to loopback and use dynamically assigned ports. S3 uses an in-process HTTP server backed by gofakes3, not a real S3 service.

Select a suite or case with Go's `-run` filter:

```sh
TEST_INTEGRATION=true go test -count=1 -v ./test -run '^TestIntegrationBackup$/^full$' -timeout=20m
TEST_INTEGRATION=true go test -count=1 -v ./test -run '^TestIntegrationVariants$' -timeout=20m
TEST_INTEGRATION=true go test -count=1 -v ./test -run '^TestIntegrationParallelDatabases$' -timeout=20m
TEST_INTEGRATION=true go test -count=1 -v ./test -run '^TestIntegrationCLI$' -timeout=20m
TEST_INTEGRATION=true go test -count=1 -v ./test -run '^TestIntegrationRestore$' -timeout=20m
```

`TEST_INTEGRATION` is the runtime gate; the `integration` build tag is unnecessary. Each top-level suite runs independently and may run concurrently. Target cases within a backup suite run sequentially and use unique storage prefixes. SMB and S3 start only when a selected target needs them.

## Layout

- `containers_test.go`, `start_database_test.go`: Docker lifecycle, bounded readiness probes, exec output capture, failure logs, and immediate cleanup registration.
- `smb_readiness_test.go`: protocol readiness for guest, authenticated, and domain-qualified SMB access, including mounting shares and creating/removing a probe file. A listening TCP port alone is insufficient; only setup probes are retried, not backup assertions.
- `fixture_test.go`, `testdata/seed.sql`: deterministic SQL fixture and independently generated native `mysqldump` references.
- `backup_test.go`, `backup_helpers_test.go`: table-driven dump options and transport cases; complete archive/member checks and normalized SQL comparisons.
- `concurrency_test.go`, `dbmetrics_test.go`: dedicated backup-user connection bounds, observed overlap, and coverage of every database in the archive.
- `variant_test.go`: MySQL/MariaDB/Percona detection, without MySQL-specific privilege grants.
- `restore_test.go`, `restore_helpers_test.go`, `restore_scp_test.go`: separate source/destination databases, semantic schema/data checks, native dump/import compatibility, compression and transport cases, mappings, and partial-failure behavior. The SCP fixture serves one immutable archive over loopback without client authentication; SSH authentication itself is covered by storage unit tests.
- `cli_test.go`: built CLI dump/restore coverage, flag/environment/config target selection, custom hook ordering and overrides, and failure exit status. Hook assertions use the Docker CLI to query the destination while hooks execute.
- `archive_helpers_test.go`: fast regression tests for the assertions themselves, including large lines, stream failures, and damaged archives.

Most cases call `core.Executor` directly. Restore cases share servers and run sequentially, reset destination databases before each case, and verify the source is unchanged. Snapshots compare rows, columns, indexes, object inventories, and foreign keys; behavioral checks exercise views, routines, triggers, auto-increment, and constraint enforcement. The data includes large inserts, Unicode, escaping, NULL, binary, decimals, JSON, and temporal values.

Name mappings currently rewrite `CREATE DATABASE` and `USE` only. The qualified-view mapping case documents the error when a view still references its original schema. Failed SQL restores may leave committed DDL on the destination; tests assert that state rather than assume full rollback.

## Cleanup and diagnostics

Containers get unique names and the `mysqltest` label. Resource creation registers `t.Cleanup` immediately, including on partial setup failure. Failed suites print container logs before removal. To print logs on success too, use `-tags=logs`. To retain containers for inspection, use `-tags=keepcontainers` (host temporary files are still cleaned up).

For abandoned runs, `make clean-test` removes **all** containers labeled `mysqltest`; do not run it while another test invocation is active.

When adding cases, keep service setup inside the selected test, close SQL handles, pass credentials explicitly, and avoid process-wide environment or umask changes. Register cleanup in creation order so dependent resources are removed before their directories and clients.
