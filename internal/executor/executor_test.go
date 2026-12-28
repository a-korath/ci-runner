package executor

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// These tests use the real Docker daemon. Run `go test -short` to skip them.
// Set CI_RUNNER_IMAGE to test an image other than the default.
func newExecutor(t *testing.T) *Executor {
	t.Helper()
	if testing.Short() {
		t.Skip("needs Docker")
	}
	e, err := New(cmp.Or(os.Getenv("CI_RUNNER_IMAGE"), DefaultImage))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if err := e.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e
}

// uniqueName returns a container name that is removed when the test ends.
func uniqueName(t *testing.T, e *Executor) string {
	name := fmt.Sprintf("cir-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if err := e.Remove(context.Background(), name); err != nil {
			t.Error(err)
		}
	})
	return name
}

func find(t *testing.T, e *Executor, name string) (Container, bool) {
	t.Helper()
	list, err := e.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.Name == name {
			return c, true
		}
	}
	return Container{}, false
}

func waitExited(t *testing.T, e *Executor, name string) Container {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if c, ok := find(t, e, name); ok && c.State == Exited {
			return c
		}
	}
	t.Fatalf("%s did not exit", name)
	return Container{}
}

// sh runs a script under the real profile and returns its output.
func sh(t *testing.T, e *Executor, script string) string {
	t.Helper()
	name := uniqueName(t, e)
	if err := e.run(t.Context(), e.options(name, "bash", "-c", script)); err != nil {
		t.Fatal(err)
	}
	waitExited(t, e, name)
	logs, err := e.docker.ContainerLogs(t.Context(), name, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	var out bytes.Buffer
	if _, err := stdcopy.StdCopy(&out, &out, logs); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestNewRejectsUnpinnedImage(t *testing.T) {
	if _, err := New("ghcr.io/actions/actions-runner:latest"); err == nil {
		t.Fatal("want error")
	}
}

func TestLifecycle(t *testing.T) {
	e := newExecutor(t)
	name := uniqueName(t, e)

	if _, err := e.docker.ContainerCreate(t.Context(), e.options(name, "sleep", "300")); err != nil {
		t.Fatal(err)
	}
	if c, ok := find(t, e, name); !ok || c.State != Created {
		t.Fatalf("after create: %+v, %v", c, ok)
	}
	if _, err := e.docker.ContainerStart(t.Context(), name, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if c, ok := find(t, e, name); !ok || c.State != Running {
		t.Fatalf("after start: %+v, %v", c, ok)
	}
	for range 2 { // the second Remove finds nothing and must still succeed
		if err := e.Remove(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	if c, ok := find(t, e, name); ok {
		t.Fatalf("still listed after Remove: %+v", c)
	}
}

// After a crash, the scaler and the reconciler can remove the same container at
// once. Docker refuses the second request, but the container still goes away.
func TestRemoveAtTheSameTime(t *testing.T) {
	e := newExecutor(t)
	for range 3 {
		name := uniqueName(t, e)
		if err := e.run(t.Context(), e.options(name, "sleep", "300")); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if err := e.Remove(t.Context(), name); err != nil {
					t.Error(err)
				}
				_, err := e.docker.ContainerInspect(t.Context(), name, client.ContainerInspectOptions{})
				if !errdefs.IsNotFound(err) {
					t.Errorf("still there after Remove (err = %v)", err)
				}
			})
		}
		wg.Wait()
	}
}

func TestFinishLetsContainerExit(t *testing.T) {
	e := newExecutor(t)
	name := uniqueName(t, e)
	opts := e.options(name, "bash", "-c", "sleep 1; echo bye > /data/bye")
	opts.HostConfig.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/data"}}
	opts.Config.User = "root" // the volume is owned by root
	t.Cleanup(func() {
		// Runs before the container's own cleanup, so remove that first.
		e.Remove(context.Background(), name)
		if _, err := e.docker.VolumeRemove(context.Background(), name, client.VolumeRemoveOptions{}); err != nil {
			t.Error(err)
		}
	})
	if err := e.run(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if err := e.Finish(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	if c, ok := find(t, e, name); ok {
		t.Fatalf("still listed after Finish: %+v", c)
	}
	// The file proves it ran to the end instead of being killed.
	check := uniqueName(t, e)
	opts.Name, opts.Config.Labels = check, map[string]string{nameLabel: check}
	opts.Config.Cmd = []string{"test", "-e", "/data/bye"}
	if err := e.run(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	waitExited(t, e, check)
	info, err := e.docker.ContainerInspect(t.Context(), check, client.ContainerInspectOptions{})
	if err != nil || info.Container.State.ExitCode != 0 {
		t.Fatalf("container was killed before it finished (%+v, %v)", info.Container.State, err)
	}
	if err := e.Remove(t.Context(), check); err != nil {
		t.Fatal(err)
	}
}

// Start launches the real runner. A bad JIT config makes it exit by itself.
func TestStartRunsRunnerAndReportsExit(t *testing.T) {
	e := newExecutor(t)
	name := uniqueName(t, e)
	before := time.Now()
	if err := e.Start(t.Context(), name, "not-a-jit-config"); err != nil {
		t.Fatal(err)
	}
	c := waitExited(t, e, name)
	// Allow for clock drift between Docker's VM and this machine.
	if c.ExitedAt.Before(before.Add(-5*time.Second)) || c.ExitedAt.After(time.Now().Add(5*time.Second)) {
		t.Errorf("ExitedAt = %v, started at %v", c.ExitedAt, before)
	}
}

func TestProfileIsLockedDown(t *testing.T) {
	e := newExecutor(t)
	out := sh(t, e, `
		echo "uid=$(id -u)"
		grep -E '^(CapEff|CapBnd|NoNewPrivs|Seccomp):' /proc/self/status | tr -d '\t'
		sudo -n true 2>/dev/null && echo sudo=works || echo sudo=blocked
		test -e /var/run/docker.sock && echo sock=present || echo sock=absent
		echo "mem=$(cat /sys/fs/cgroup/memory.max) swap=$(cat /sys/fs/cgroup/memory.swap.max)"
		echo "pids=$(cat /sys/fs/cgroup/pids.max) cpu=$(cat /sys/fs/cgroup/cpu.max)"
	`)
	for _, want := range []string{
		"uid=1001\n",
		"CapEff:0000000000000000\n", "CapBnd:0000000000000000\n",
		"NoNewPrivs:1\n", "Seccomp:2\n",
		"sudo=blocked\n", "sock=absent\n",
		fmt.Sprintf("mem=%d swap=0\n", memoryBytes),
		fmt.Sprintf("pids=%d cpu=%d 100000\n", maxPIDs, cpus*100000),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// ADR 0002: nothing a job writes survives it.
func TestNothingSurvivesAJob(t *testing.T) {
	e := newExecutor(t)
	const dirs = `/home/runner /tmp /var/tmp /dev/shm`
	out := sh(t, e, `for d in `+dirs+`; do echo x > $d/marker && echo "wrote $d"; done`)
	if n := strings.Count(out, "wrote "); n != 4 {
		t.Fatalf("job A wrote %d of 4 files:\n%s", n, out)
	}
	out = sh(t, e, `for d in `+dirs+`; do test -e $d/marker && echo "found $d"; done; echo checked`)
	if out != "checked\n" {
		t.Fatalf("job B saw job A's files:\n%s", out)
	}
}

func TestRemoveDeletesAnonymousVolumes(t *testing.T) {
	e := newExecutor(t)
	name := uniqueName(t, e)
	opts := e.options(name, "sleep", "300")
	opts.Config.Volumes = map[string]struct{}{"/data": {}}
	if err := e.run(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	info, err := e.docker.ContainerInspect(t.Context(), name, client.ContainerInspectOptions{})
	if err != nil || len(info.Container.Mounts) != 1 {
		t.Fatalf("want one volume, got %+v, %v", info.Container.Mounts, err)
	}
	volume := info.Container.Mounts[0].Name
	if err := e.Remove(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	if _, err := e.docker.VolumeInspect(t.Context(), volume, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatalf("volume %s still exists (err = %v)", volume, err)
	}
}

func TestJobsCannotReachEachOther(t *testing.T) {
	e := newExecutor(t)
	name := uniqueName(t, e)
	if err := e.run(t.Context(), e.options(name, "python3", "-m", "http.server", "8000")); err != nil {
		t.Fatal(err)
	}
	info, err := e.docker.ContainerInspect(t.Context(), name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ip := info.Container.NetworkSettings.Networks[networkName].IPAddress.String()

	// Prove the server is up, so a failed connection below means it was blocked.
	probe := `for i in $(seq 1 20); do curl -s -o /dev/null -m 1 http://%s:8000/ && echo reached && exit; sleep 0.2; done; echo blocked`
	exec, err := e.docker.ExecCreate(t.Context(), name, client.ExecCreateOptions{
		Cmd: []string{"bash", "-c", fmt.Sprintf(probe, ip) + ` | grep -q reached`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.docker.ExecStart(t.Context(), exec.ID, client.ExecStartOptions{Detach: true}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		r, err := e.docker.ExecInspect(t.Context(), exec.ID, client.ExecInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !r.Running {
			if r.ExitCode != 0 {
				t.Fatal("server never came up")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the server")
		}
	}

	if out := sh(t, e, fmt.Sprintf(probe, ip)); out != "blocked\n" {
		t.Fatalf("another job reached the server: %q", out)
	}
}
