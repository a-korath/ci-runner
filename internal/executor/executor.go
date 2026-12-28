// Package executor runs each GitHub runner in a throwaway Docker container.
//
// It is the only package that builds container options. Every container gets
// the same locked-down profile (docs/adr/0001-job-state-machine.md) and nothing
// it writes outlives it (docs/adr/0002-no-shared-job-state.md).
package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// DefaultImage is actions-runner 2.339.1, pinned by digest.
const DefaultImage = "ghcr.io/actions/actions-runner@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f"

const (
	nameLabel = "ci-runner.name"

	// The pinned image needs a tag, or `docker image prune` can delete it.
	localTag = "ci-runner/runner:pinned"

	networkName = "ci-runner"
	bridgeName  = "br-ci-runner" // fixed, so host firewall rules can match it
	iccOption   = "com.docker.network.bridge.enable_icc"

	cpus        = 2
	memoryBytes = 8 << 30
	maxPIDs     = 2048

	exitWait = 10 * time.Second
)

type State string

const (
	Created State = "created" // never started
	Running State = "running"
	Exited  State = "exited"
)

type Container struct {
	Name     string
	State    State
	ExitedAt time.Time // set only when State is Exited
}

// Executor is safe for concurrent use.
type Executor struct {
	docker *client.Client
	image  string
}

// New connects to the Docker daemon named by the environment. The image must
// be pinned: either name@sha256:..., or sha256:... for one built on this host.
func New(image string) (*Executor, error) {
	if !strings.HasPrefix(image, "sha256:") && !strings.Contains(image, "@sha256:") {
		return nil, fmt.Errorf("image %q must be pinned: use name@sha256:... or a local image ID", image)
	}
	docker, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("connect to docker: %w", err)
	}
	return &Executor{docker: docker, image: image}, nil
}

func (e *Executor) Close() error { return e.docker.Close() }

// Prepare pulls the runner image and creates the job network if either is
// missing. Call it once, before the first Start.
func (e *Executor) Prepare(ctx context.Context) error {
	if err := e.ensureImage(ctx); err != nil {
		return fmt.Errorf("prepare image: %w", err)
	}
	if err := e.ensureNetwork(ctx); err != nil {
		return fmt.Errorf("prepare network: %w", err)
	}
	return nil
}

func (e *Executor) ensureImage(ctx context.Context) error {
	_, err := e.docker.ImageInspect(ctx, e.image)
	if errdefs.IsNotFound(err) && !strings.HasPrefix(e.image, "sha256:") {
		var pull client.ImagePullResponse
		if pull, err = e.docker.ImagePull(ctx, e.image, client.ImagePullOptions{}); err == nil {
			err = pull.Wait(ctx)
		}
	}
	if err != nil {
		return err
	}
	_, err = e.docker.ImageTag(ctx, client.ImageTagOptions{Source: e.image, Target: localTag})
	return err
}

func (e *Executor) ensureNetwork(ctx context.Context) error {
	existing, err := e.docker.NetworkInspect(ctx, networkName, client.NetworkInspectOptions{})
	if err == nil {
		// Never run jobs on a network that lets them reach each other.
		if existing.Network.Options[iccOption] != "false" {
			return fmt.Errorf("network %q exists without %s=false; remove it and retry", networkName, iccOption)
		}
		return nil
	}
	if !errdefs.IsNotFound(err) {
		return err
	}
	ipv6 := false
	_, err = e.docker.NetworkCreate(ctx, networkName, client.NetworkCreateOptions{
		Driver:     "bridge",
		EnableIPv6: &ipv6,
		Options: map[string]string{
			iccOption:                        "false",
			"com.docker.network.bridge.name": bridgeName,
		},
	})
	return err
}

// Start creates and starts a runner container. On error a container may be
// left behind, so the caller must still call Remove.
func (e *Executor) Start(ctx context.Context, name, jitConfig string) error {
	if name == "" || jitConfig == "" {
		return errors.New("start runner: name and JIT config are required")
	}
	return e.run(ctx, e.options(name, "./run.sh", "--jitconfig", jitConfig))
}

func (e *Executor) run(ctx context.Context, opts client.ContainerCreateOptions) error {
	created, err := e.docker.ContainerCreate(ctx, opts)
	if err != nil {
		return fmt.Errorf("create container %s: %w", opts.Name, err)
	}
	if _, err := e.docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start container %s: %w", opts.Name, err)
	}
	return nil
}

// options is the locked-down profile. There are no mounts, and Docker's
// default seccomp profile applies because nothing here overrides it.
func (e *Executor) options(name string, cmd ...string) client.ContainerCreateOptions {
	pids, init := int64(maxPIDs), true
	return client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image:  e.image,
			User:   "runner",
			Cmd:    cmd,
			Labels: map[string]string{nameLabel: name},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: networkName,
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges"}, // also disables sudo
			Init:        &init,                         // reaps processes that jobs leave behind
			LogConfig:   container.LogConfig{Type: "local", Config: map[string]string{"max-size": "10m", "max-file": "2"}},
			Resources: container.Resources{
				NanoCPUs:   cpus * 1e9,
				Memory:     memoryBytes,
				MemorySwap: memoryBytes, // same as Memory, so no swap
				PidsLimit:  &pids,
			},
			// ponytail: no disk quota, so a job can fill the host disk. Add
			// StorageOpt "size" once the host has a filesystem that supports it.
		},
	}
}

// Remove kills the container if it is running and deletes it with its
// volumes. Removing one that is gone, or is already being removed, is not an
// error.
func (e *Executor) Remove(ctx context.Context, name string) error {
	_, err := e.docker.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if errdefs.IsConflict(err) {
		err = e.waitRemoved(ctx, name) // someone else is already removing it
	}
	if err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove container %s: %w", name, err)
	}
	return nil
}

func (e *Executor) waitRemoved(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, exitWait)
	defer cancel()
	wait := e.docker.ContainerWait(ctx, name, client.ContainerWaitOptions{Condition: container.WaitConditionRemoved})
	select {
	case result := <-wait.Result:
		if result.Error != nil {
			return errors.New(result.Error.Message)
		}
		return nil
	case err := <-wait.Error:
		return err
	}
}

// Finish removes a container whose job is over. GitHub reports a job complete
// just before the runner exits, so this gives it a moment to exit by itself.
func (e *Executor) Finish(ctx context.Context, name string) error {
	waitCtx, cancel := context.WithTimeout(ctx, exitWait)
	defer cancel()
	wait := e.docker.ContainerWait(waitCtx, name, client.ContainerWaitOptions{})
	select {
	case <-wait.Result:
	case <-wait.Error: // timed out or already gone; Remove handles both
	}
	return e.Remove(ctx, name)
}

// List returns every container this package created, in any state.
func (e *Executor) List(ctx context.Context) ([]Container, error) {
	list, err := e.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", nameLabel),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []Container
	for _, item := range list.Items {
		c := Container{Name: item.Labels[nameLabel]}
		switch item.State {
		case container.StateCreated:
			c.State = Created
		case container.StateExited, container.StateDead, container.StateRemoving:
			c.State = Exited
			// The list doesn't include the exit time.
			info, err := e.docker.ContainerInspect(ctx, item.ID, client.ContainerInspectOptions{})
			if errdefs.IsNotFound(err) {
				continue // removed since we listed it
			}
			if err != nil {
				return nil, fmt.Errorf("inspect container %s: %w", c.Name, err)
			}
			if c.ExitedAt, err = time.Parse(time.RFC3339Nano, info.Container.State.FinishedAt); err != nil {
				return nil, fmt.Errorf("inspect container %s: %w", c.Name, err)
			}
		default:
			c.State = Running
		}
		out = append(out, c)
	}
	return out, nil
}
