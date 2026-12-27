# Contributing

## Build Process

This github repo is the source for the mysql-backup image. The actual image is stored on the docker hub at `databack/mysql-backup`, and is triggered with each commit to the source by automated build via Webhooks.

There are 2 builds: 1 for version based on the git tag, and another for the particular version number.

## Tests

Use the Go version from `go.mod` and a running Docker daemon for integration tests:

```sh
make unit_test
make integration_test
# or both:
make test
```

See [the integration test guide](../test/README.md) for prerequisites, focused runs, and diagnostics. CI builds the binary, runs golangci-lint and `make vet`, then runs unit and integration tests once each.
