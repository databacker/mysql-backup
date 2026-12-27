package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/databacker/mysql-backup/pkg/database"
	"github.com/google/uuid"
	mobyarchive "github.com/moby/go-archive"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// dockerContext owns resources for one suite. Cleanup is registered before startup
// can fail, and runs before the client's context is cancelled.
type dockerContext struct {
	cli *client.Client
	t   *testing.T
	ctx context.Context
}

func newDockerContext(t *testing.T) *dockerContext {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatalf("create Docker client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &dockerContext{cli: cli, t: t, ctx: ctx}
}

// Drain output while the process runs: waiting first can deadlock on large dumps.
func (d *dockerContext) execInContainer(ctx context.Context, cid string, cmd []string) (stdout, stderr []byte, exitCode int, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	created, err := d.cli.ExecCreate(ctx, cid, client.ExecCreateOptions{AttachStdout: true, AttachStderr: true, Cmd: cmd})
	if err != nil {
		return nil, nil, 0, err
	}
	attached, err := d.cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, nil, 0, err
	}
	defer attached.Close()
	// Attach is a hijacked connection; close it explicitly on cancellation.
	stop := context.AfterFunc(ctx, func() { attached.Close() })
	defer stop()
	var out, diagnostic bytes.Buffer
	if _, err := stdcopy.StdCopy(&out, &diagnostic, attached.Reader); err != nil {
		return nil, nil, 0, err
	}
	for {
		state, err := d.cli.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
		if err != nil {
			return nil, nil, 0, err
		}
		if !state.Running {
			return out.Bytes(), diagnostic.Bytes(), state.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, 0, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Probe the published endpoint used by the application, independently of any
// native client installed inside a particular database image.
func (d *dockerContext) waitForDatabase(server containerPort, user, pass string) error {
	ctx, cancel := context.WithTimeout(d.ctx, 90*time.Second)
	defer cancel()
	conn := &database.Connection{Host: "127.0.0.1", Port: server.port, User: user, Pass: pass}
	db, err := conn.MySQL()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var last error
	for {
		probe, stop := context.WithTimeout(ctx, 2*time.Second)
		last = db.PingContext(probe)
		stop()
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("database readiness: %w (%v)", ctx.Err(), last)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (d *dockerContext) grantFixturePrivileges(cid string) error {
	_, stderr, code, err := d.execInContainer(d.ctx, cid, []string{"mysql", "-u" + mysqlRootUser, "-p" + mysqlRootPass, "-e", "GRANT PROCESS ON *.* TO 'user'@'%'; GRANT SYSTEM_VARIABLES_ADMIN ON *.* TO 'user'@'%'; SET GLOBAL log_bin_trust_function_creators = 1;"})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("grant fixture privileges: %s", stderr)
	}
	return nil
}

func (d *dockerContext) startSMBContainer(image, name, base string) (cid string, port int, err error) {
	return d.startContainer(image, name, "445/tcp", []string{fmt.Sprintf("%s:/share/backups", base)}, nil, nil)
}

func (d *dockerContext) startContainer(image, name, portMap string, binds []string, cmd []string, env []string) (cid string, port int, err error) {
	ctx := d.ctx

	// Configure the requested service container
	containerConfig := &container.Config{
		Image: image,
		Cmd:   cmd,
		Labels: map[string]string{
			"mysqltest": "",
		},
		Env: env,
	}
	hostConfig := &container.HostConfig{
		Binds: binds,
	}
	var containerPort network.Port
	if portMap != "" {
		containerPort, err = network.ParsePort(portMap)
		if err != nil {
			return "", 0, fmt.Errorf("invalid container port %q: %w", portMap, err)
		}
		containerConfig.ExposedPorts = network.PortSet{
			containerPort: struct{}{},
		}
		hostIP, err := netip.ParseAddr("127.0.0.1")
		if err != nil {
			return "", 0, fmt.Errorf("invalid host IP: %w", err)
		}
		hostConfig.PortBindings = network.PortMap{
			containerPort: []network.PortBinding{{HostIP: hostIP, HostPort: ""}},
		}
	}
	resp, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     containerConfig,
		Platform:   fixturePlatform(image),
		HostConfig: hostConfig,
		Name:       name + "-" + uuid.NewString(),
	})
	if err != nil {
		return
	}
	cid = resp.ID
	d.t.Cleanup(func() {
		if d.t.Failed() {
			if err := d.logContainers(cid); err != nil {
				d.t.Logf("container logs: %v", err)
			}
		} else if err := logContainers(d, cid); err != nil {
			d.t.Logf("container logs: %v", err)
		}
		if err := teardown(d, cid); err != nil {
			d.t.Errorf("container cleanup: %v", err)
		}
	})
	_, err = d.cli.ContainerStart(ctx, cid, client.ContainerStartOptions{})
	if err != nil {
		return
	}

	// Retrieve the randomly assigned port
	if portMap == "" {
		return
	}
	var (
		maxRetries = 3
		delay      = 500 * time.Millisecond
		inspect    client.ContainerInspectResult
	)
	for i := 0; i < maxRetries; i++ {
		// Inspect the container
		inspect, err = d.cli.ContainerInspect(ctx, cid, client.ContainerInspectOptions{})
		if err != nil {
			return
		}

		// Check the desired status
		if inspect.Container.State.Running && len(inspect.Container.NetworkSettings.Ports[containerPort]) > 0 {
			break
		}

		// Wait for delay ms before trying again
		time.Sleep(delay)
	}

	if len(inspect.Container.NetworkSettings.Ports[containerPort]) == 0 {
		err = fmt.Errorf("no port mapping found for container %s %s port %s", cid, name, containerPort)
		return
	}
	portStr := inspect.Container.NetworkSettings.Ports[containerPort][0].HostPort
	port, err = strconv.Atoi(portStr)

	return
}

func (d *dockerContext) makeSMB(smbImage string) error {
	ctx := d.ctx

	// Build the smbImage
	buildSMBImageOpts := client.ImageBuildOptions{
		Context: nil,
		Tags:    []string{smbImage},
		Remove:  true,
	}

	tar, err := mobyarchive.TarWithOptions("ctr/", &mobyarchive.TarOptions{})
	if err != nil {
		return fmt.Errorf("failed to create tar archive: %w", err)
	}
	buildSMBImageOpts.Context = io.NopCloser(tar)

	resp, err := d.cli.ImageBuild(ctx, buildSMBImageOpts.Context, buildSMBImageOpts)
	if err != nil {
		return fmt.Errorf("failed to build smb image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return d.consumeDockerProgress(resp.Body)
}

// Docker reports some pull/build failures inside an otherwise successful HTTP stream.
func (d *dockerContext) consumeDockerProgress(r io.Reader) error {
	decoder := json.NewDecoder(r)
	for {
		var message struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := decoder.Decode(&message); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if message.Error != "" {
			return errors.New(message.Error)
		}
		if message.Stream != "" {
			d.t.Log(strings.TrimSpace(message.Stream))
		}
	}
}

func (d *dockerContext) logContainers(cids ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, cid := range cids {
		logOptions := client.ContainerLogsOptions{
			ShowStdout: true,
			ShowStderr: true,
			Tail:       "200",
		}
		logs, err := d.cli.ContainerLogs(ctx, cid, logOptions)
		if err != nil {
			return fmt.Errorf("failed to get logs for container %s: %w", cid, err)
		}
		defer func() {
			_ = logs.Close()
		}()

		if _, err := stdcopy.StdCopy(os.Stdout, os.Stderr, logs); err != nil {
			return fmt.Errorf("failed to stream logs for container %s: %w", cid, err)
		}
	}
	return nil
}

func (d *dockerContext) rmContainers(cids ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var errs []error
	for _, cid := range cids {
		if cid == "" {
			continue
		}
		if _, err := d.cli.ContainerRemove(ctx, cid, client.ContainerRemoveOptions{RemoveVolumes: true, Force: true}); err != nil {
			errs = append(errs, fmt.Errorf("remove container %s: %w", cid, err))
		}
	}
	return errors.Join(errs...)
}
