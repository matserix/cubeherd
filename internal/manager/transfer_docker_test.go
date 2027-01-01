package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"cubeherd/internal/api"
	"cubeherd/internal/config"
	"cubeherd/internal/docker"
	"cubeherd/internal/server"
)

// These tests use the real Docker and are skipped without it or the image. Their containers only run a shell, sleep
// or tar, never a Minecraft server, and everything they create is named movetest-* or mc-movetest-*.

const testTag = "java21"

func dockerFixture(t *testing.T) (*Manager, *server.Server) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker command")
	}
	dc, err := docker.New()
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := dc.ImageEnv(ctx, server.Image+":"+testTag); err != nil {
		t.Skip("no Docker or no image: ", err)
	}
	dir := t.TempDir()
	st, err := server.NewStore(dir)
	check(t, err)
	cfg, err := config.Load(dir)
	check(t, err)
	m := New(dc, st, cfg, nil)
	s := newServer(fmt.Sprintf("movetest-%d", time.Now().UnixNano()))
	s.JavaTag = testTag
	check(t, st.Save(s, m.globals()))
	t.Cleanup(func() { // root in a container may delete what the test cannot
		run(t, "", "run", "--rm", "--name", s.ID+"-clean", "--network", "none", "-v", dir+":/x", "--entrypoint", "sh", s.ImageRef(), "-c", "rm -rf /x/servers/*/data")
	})
	if err := os.WriteFile(filepath.Join(st.DataDir(s), "probe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out := run(t, "", "run", "--rm", "--name", s.ID+"-probe", "--network", "none", "-v", st.DataDir(s)+":/data", "--entrypoint", "ls", s.ImageRef(), "/data"); out != "probe\n" {
		t.Skip("Docker does not see the test's folders")
	}
	check(t, os.Remove(filepath.Join(st.DataDir(s), "probe")))
	return m, s
}

func run(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = strings.NewReader(stdin), &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %v: %v %s", args, err, stderr.String())
	}
	return string(out)
}

// fillScript creates names and types that are easy to get wrong.
const fillScript = `set -e
cd /data
mkdir -p 'with space/deep er' empty 'ünï çödé 世界' world -- -dir
echo a >'with space/deep er/a b'
printf b >'new
line'
echo c >-rf
echo c2 >--help
echo d >'ünï çödé 世界/dätei'
echo e >'quote"and\back'
echo star >'*'
touch zero
head -c 3000000 /dev/urandom >world/r.0.0.mca
long=$(printf 'x%.0s' $(seq 1 200)); mkdir -p "$long"; echo long >"$long/$long"
ln -s world/r.0.0.mca relative
ln -s /etc/passwd absolute
ln -s ../../outside world/up
ln -s missing dangling
ln world/r.0.0.mca hard
mkdir world/.paused; echo keep >world/.paused/x
echo secret >private; chmod 600 private
echo run >run.sh; chmod 755 run.sh
mkdir readonly; echo r >readonly/r; chmod 444 readonly/r
chown -R -h 1000:1000 .
chown 1234:4321 private
touch -h -d '2020-01-02 03:04:05.678' relative absolute world/up dangling
touch -d '2021-02-03 04:05:06.789' world/r.0.0.mca zero empty
touch -d '1999-12-31 23:59:59' world
chmod 555 readonly
touch .paused; mkdir .cubeherd-restore-1; echo stash >.cubeherd-restore-1/entries
chmod 750 .; touch -d '2022-03-04 05:06:07.8' .`

const listScript = `cd /data
find . -path ./.paused -prune -o -printf '%p|%y|%m|%U:%G|%l|%Ts\n' | sort
find . -path ./.paused -prune -o -type f -print0 | sort -z | xargs -0 sha256sum --`

func TestDataPartRoundTrip(t *testing.T) {
	for _, kind := range []string{"folder", "volume"} {
		t.Run(kind, func(t *testing.T) {
			m, s := dockerFixture(t)
			ctx := context.Background()
			mount := m.Store.DataDir(s)
			if kind == "volume" {
				mount = s.ID + "-vol"
				run(t, "", "volume", "create", mount)
				t.Cleanup(func() { run(t, "", "volume", "rm", mount) })
				s.DataVol = mount
				check(t, m.Store.Save(s, m.globals()))
			}
			shell := func(mount, script string) string {
				return run(t, script, "run", "--rm", "-i", "--name", s.ID+"-sh", "--network", "none", "-v", mount+":/data", "--entrypoint", "sh", s.ImageRef(), "-s")
			}
			fill := fillScript
			if runtime.GOOS != "linux" {
				// In a folder shared by Docker Desktop even root cannot write into a folder without the w bit.
				fill = strings.Replace(fill, "chmod 555 readonly", "chmod 755 readonly", 1)
				if kind == "volume" { // links have the mode 755 there instead of 777
					fill = strings.ReplaceAll(fill, "\nln -s ", "\n: ")
					fill = strings.Replace(fill, " relative absolute world/up dangling", " zero", 1)
				}
			}
			shell(mount, fill)
			src, err := m.TransferSource(ctx, s.ID)
			if err != nil || src.Bytes < 3000000 || src.Running {
				t.Errorf("source = %+v, %v", src, err)
			}
			lockMove(t, m, s.ID, server.MoveMoving)

			target := *s
			target.ID, target.DataVol = s.ID+"-b", ""
			check(t, m.stage(ctx, &target, testMove)) // without pulling
			write(t, filepath.Join(m.Store.DataDir(&target), "world/leftover"), "of an earlier attempt")
			sum := sha256.New()
			pr, pw := io.Pipe()
			exported := make(chan error, 1)
			go func() {
				err := m.TransferExport(ctx, s.ID, testMove, api.PartData, io.MultiWriter(pw, sum))
				pw.CloseWithError(err)
				exported <- err
			}()
			err = m.TransferImport(ctx, target.ID, testMove, api.PartData, pr)
			check(t, errors.Join(err, <-exported))

			want, got := shell(mount, listScript), shell(m.Store.DataDir(&target), listScript)
			if want != got || !strings.Contains(want, "|1234:4321|") || strings.Count(want, "\n") < 30 {
				t.Errorf("source:\n%s\ntarget:\n%s", want, got)
			}
			digest, err := m.TransferDigest(ctx, target.ID, testMove, api.PartData)
			if err != nil || digest != hex.EncodeToString(sum.Sum(nil)) {
				t.Errorf("digest = %s, %v", digest, err)
			}
			if left := shell(m.Store.DataDir(&target), "ls -A /data"); !strings.Contains(left, ".cubeherd-restore") || strings.Contains(left, ".paused") {
				t.Errorf("not everything but .paused was copied:\n%s", left)
			}
			// One byte, with the time and size as before.
			shell(m.Store.DataDir(&target), `cd /data/world; touch -r r.0.0.mca /tmp/t; printf '\000\001\002\003\004\005\006\007' | dd of=r.0.0.mca bs=1 seek=1000000 conv=notrunc 2>/dev/null; touch -r /tmp/t r.0.0.mca`)
			if d, err := m.TransferDigest(ctx, target.ID, testMove, api.PartData); err != nil || d == digest {
				t.Errorf("a changed file gives %s, %v", d, err)
			}
			check(t, m.TransferAbort(ctx, target.ID, testMove))
			if m.ServerExists(target.ID) {
				t.Error("abort left the folder")
			}
			if out := run(t, "", "ps", "-aq", "--filter", "name="+s.ID); out != "" {
				t.Errorf("containers are left: %s", out)
			}
		})
	}
}

func TestExportFailsWhenTarFails(t *testing.T) {
	m, s := dockerFixture(t)
	ctx := context.Background()
	lockMove(t, m, s.ID, server.MoveMoving)
	old := writerWait
	writerWait = 0
	t.Cleanup(func() { writerWait = old })
	name := s.ID + "-writer"
	run(t, "", "run", "-d", "--name", name, "--network", "none", "-v", m.Store.DataDir(s)+":/data", "--entrypoint", "sh", s.ImageRef(), "-c",
		"head -c 100000000 /dev/zero >/data/big; touch /data/ready; while :; do echo x >>/data/big; done")
	stopped := false
	stop := func() {
		if !stopped {
			run(t, "", "rm", "-f", name)
			stopped = true
		}
	}
	t.Cleanup(stop)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(m.Store.DataDir(s), "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the writer does not start")
		}
	}
	// A container that can write rules the copy out.
	if err := m.TransferExport(ctx, s.ID, testMove, api.PartData, io.Discard); err == nil || !strings.Contains(err.Error(), name) {
		t.Errorf("export with a running writer = %v", err)
	}
	// tar ends with 1 when a file changes under it.
	err := m.sendPart(ctx, s, "export", s.ImageRef(), api.PartData, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "changed as we read it") {
		t.Errorf("err = %v, want tar's message", err)
	}
	stop()

	// A writer that fails and a caller that gives up end the helper.
	broken := errors.New("connection lost")
	if err := m.TransferExport(ctx, s.ID, testMove, api.PartData, writerFunc(func([]byte) (int, error) { return 0, broken })); !errors.Is(err, broken) {
		t.Errorf("err = %v, want the writer's", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	if err := m.TransferExport(cctx, s.ID, testMove, api.PartData, writerFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want canceled", err)
	}
	target := *s
	target.ID = s.ID + "-b"
	check(t, m.stage(ctx, &target, testMove))
	if err := m.TransferImport(ctx, target.ID, testMove, api.PartData, strings.NewReader(strings.Repeat("no tar", 1000))); err == nil {
		t.Error("imported something that is no tar")
	}
	if out := run(t, "", "ps", "-aq", "--filter", "name="+s.ID); out != "" {
		t.Errorf("containers are left: %s", out)
	}
	if err := m.sendPart(ctx, &server.Server{ID: s.ID, DataVol: s.ID + "-none"}, "export", s.ImageRef(), api.PartData, io.Discard); err == nil {
		t.Error("exported a volume that does not exist")
	}
}

func TestLockStopsContainer(t *testing.T) {
	m, s := dockerFixture(t)
	ctx := context.Background()
	t.Cleanup(func() { run(t, "", "rm", "-f", s.Container()) })
	run(t, "", "run", "-d", "--name", s.Container(), "--network", "none", "--restart", "unless-stopped", "--label", "cubeherd.id="+s.ID, "-v", m.Store.DataDir(s)+":/data", "--entrypoint", "sh", s.ImageRef(), "-c",
		`trap 'echo saved >/data/world; exit 0' TERM; while :; do sleep 0.1; done`)
	got, err := m.TransferLock(ctx, s.ID, server.Move{ID: testMove})
	if err != nil || !got.Move.WasRunning {
		t.Fatalf("lock = %+v, %v", got, err)
	}
	if b, _ := os.ReadFile(filepath.Join(m.Store.DataDir(s), "world")); string(b) != "saved\n" {
		t.Errorf("the container was killed: %q", b)
	}
	check(t, m.TransferExport(ctx, s.ID, testMove, api.PartData, io.Discard))
	policy := func(want string) {
		t.Helper()
		if c, err := m.Docker.Inspect(ctx, s.Container()); err != nil || c.State.Running || c.HostConfig.RestartPolicy.Name != want {
			t.Errorf("container = %+v, %v, want it down with the restart policy %s", c, err, want)
		}
	}
	policy("no")
	check(t, m.TransferUnlock(ctx, s.ID, testMove, false))
	if c, err := m.Docker.Inspect(ctx, s.Container()); !errors.Is(err, docker.ErrNotFound) {
		t.Errorf("container = %+v, %v, want it gone", c, err)
	}
	if b, _ := os.ReadFile(filepath.Join(m.Store.DataDir(s), "world")); string(b) != "saved\n" {
		t.Errorf("the data is gone: %q", b)
	}
}

func TestAbortRemovesRealNetwork(t *testing.T) {
	m, s := dockerFixture(t)
	ctx := context.Background()
	target := *s
	target.ID = s.ID + "-b"
	check(t, m.stage(ctx, &target, testMove))
	net := target.Project() + "_default"
	run(t, "", "network", "create", "--label", "com.docker.compose.project="+target.Project(), net)
	other := target.Project() + "_other" // of a foreign project with the same name
	run(t, "", "network", "create", "--label", "com.docker.compose.project="+target.Project(), other)
	t.Cleanup(func() { exec.Command("docker", "network", "rm", net, other).Run() })
	check(t, m.TransferAbort(ctx, target.ID, testMove))
	if out := run(t, "", "network", "ls", "--format", "{{.Name}}", "--filter", "name="+target.Project()); out != other+"\n" {
		t.Errorf("networks left: %q, want only %s", out, other)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
