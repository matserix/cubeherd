package manager

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"cubeherd/internal/server"
)

func TestHostFolderSizes(t *testing.T) {
	m, s, dir := hostServer(t)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "big"), strings.Repeat("x", 5000))
	write(t, filepath.Join(dir, "world/level.dat"), "123")
	write(t, filepath.Join(dir, "world/region/deep/r.mca"), "12345")
	write(t, filepath.Join(dir, "top.txt"), "not in a folder")
	write(t, filepath.Join(dir, ".hidden/x"), "1")
	for i := range scanBatch + 10 { // more than one batch
		write(t, filepath.Join(dir, "many", strconv.Itoa(i)), "1")
	}
	check(t, os.Mkdir(filepath.Join(dir, "empty"), 0o755))
	check(t, os.Mkdir(filepath.Join(dir, "odd"), 0o755))
	check(t, syscall.Mkfifo(filepath.Join(dir, "odd/fifo"), 0o644)) // must not block
	// Links count as themselves: neither what is outside nor a loop is followed.
	check(t, os.Mkdir(filepath.Join(dir, "links"), 0o755))
	check(t, os.Symlink(outside, filepath.Join(dir, "links/out")))
	check(t, os.Symlink("..", filepath.Join(dir, "links/up")))
	check(t, os.Symlink(outside, filepath.Join(dir, "direct")))

	got, err := m.FolderSizes(context.Background(), s, "")
	want := map[string]int64{"world": 8, ".hidden": 1, "many": scanBatch + 10, "empty": 0, "odd": 0, "links": int64(len(outside) + len(".."))}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("sizes = %v, %v, want %v", got, err, want)
	}
	if got, err = m.FolderSizes(context.Background(), s, "world"); err != nil || !maps.Equal(got, map[string]int64{"region": 5}) {
		t.Errorf("sizes in world = %v, %v", got, err)
	}
	if got, err = m.FolderSizes(context.Background(), s, "direct"); !errors.Is(err, ErrOutside) {
		t.Errorf("sizes behind a link = %v, %v", got, err)
	}
}

// wantListed fails unless sizes has exactly the folders that List shows for the root of s, which must be cut off.
func wantListed(t *testing.T, m *Manager, s *server.Server, sizes map[string]int64) {
	t.Helper()
	entries, truncated, err := m.List(context.Background(), s, "")
	if err != nil || !truncated || len(entries) != maxEntries {
		t.Fatalf("List = %d entries, truncated %v, %v", len(entries), truncated, err)
	}
	if len(sizes) != maxEntries {
		t.Errorf("%d sizes, want %d", len(sizes), maxEntries)
	}
	for _, e := range entries {
		if _, ok := sizes[e.Name]; !ok {
			t.Errorf("no size for the listed folder %q", e.Name)
		}
	}
}

func TestFolderSizesOnlyOfListedFolders(t *testing.T) {
	m, s, dir := hostServer(t)
	for i := range maxEntries + 50 {
		write(t, filepath.Join(dir, strconv.Itoa(i), "x"), "1")
	}
	write(t, filepath.Join(dir, "a.txt"), "1")
	got, err := m.FolderSizes(context.Background(), s, "")
	check(t, err)
	wantListed(t, m, s, got)
}

func TestFolderSizesLeaveOutWhatTheyCannotRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	m, s, dir := hostServer(t)
	write(t, filepath.Join(dir, "good/a"), "123")
	write(t, filepath.Join(dir, "bad/seen"), "123")
	write(t, filepath.Join(dir, "bad/closed/a"), "123")
	deep := filepath.Join(dir, "deep", strings.Repeat("d/", maxScanDepth))
	check(t, os.MkdirAll(deep, 0o755))
	closed := filepath.Join(dir, "bad/closed")
	check(t, os.Chmod(closed, 0))
	t.Cleanup(func() { os.Chmod(closed, 0o755) })
	got, err := m.FolderSizes(context.Background(), s, "")
	if err != nil || !maps.Equal(got, map[string]int64{"good": 3}) {
		t.Errorf("sizes = %v, %v, want only the complete one", got, err)
	}
}

func TestFolderSizesAreBounded(t *testing.T) {
	m, s, dir := hostServer(t)
	write(t, filepath.Join(dir, "a/x"), "1")
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := m.FolderSizes(gone, s, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled scan = %v, %v", got, err)
	}
	for range maxScans {
		scanSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	got, err := m.FolderSizes(ctx, s, "")
	for range maxScans {
		<-scanSlots
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a scan ran without a slot: %v, %v", got, err)
	}
	if got, err = m.FolderSizes(context.Background(), s, ""); err != nil || got["a"] != 1 {
		t.Errorf("afterwards = %v, %v", got, err)
	}
}

func TestFolderSumReadsSplitRecords(t *testing.T) {
	out := "Da b\x0010\x0020\x00E0\x00D\nE0\x005\x00E1\x00Dempty\x00E0\x00Dcut\x007\x00"
	for _, n := range []int{1, 3, len(out)} {
		f := folderSum{sizes: map[string]int64{}}
		for b := range slices.Chunk([]byte(out), n) {
			if _, err := f.Write(b); err != nil {
				t.Fatal(err)
			}
		}
		if want := map[string]int64{"a b": 30, "empty": 0}; !maps.Equal(f.sizes, want) {
			t.Errorf("chunks of %d: %v, want %v", n, f.sizes, want)
		}
	}
	if _, err := (&folderSum{sizes: map[string]int64{}}).Write([]byte("sh: oops\x00")); err == nil {
		t.Error("garbage was accepted")
	}
}

func TestVolumeFolderSizes(t *testing.T) {
	m, s := dockerFixture(t)
	ctx := context.Background()
	s.DataVol = s.ID + "-vol"
	run(t, "", "volume", "create", s.DataVol)
	t.Cleanup(func() { run(t, "", "volume", "rm", s.DataVol) })
	check(t, m.Store.Save(s, m.globals()))
	run(t, `set -e
cd /data
mkdir -p 'with space/deep er' empty -- -dir '*' .hidden ..dots 'ünï'
printf 123 >'with space/deep er/a b'; printf 12 >'with space/new
line'
printf 1234 >-dir/-x; printf 1 >'*/x'; printf 1 >.hidden/x; printf 1 >..dots/x; printf 1 >ünï/x
head -c 2000000 /dev/zero >empty.bin
mkdir links; ln -s /usr links/out; ln -s .. links/up; ln -s /usr direct
mkdir 'new
folder'; printf 12 >'new
folder/x'`, "run", "--rm", "-i", "--name", s.ID+"-sh", "--network", "none", "-v", s.DataVol+":/data", "--entrypoint", "sh", s.ImageRef(), "-s")

	got, err := m.FolderSizes(ctx, s, "")
	want := map[string]int64{"with space": 5, "empty": 0, "-dir": 4, "*": 1, ".hidden": 1, "..dots": 1, "ünï": 1, "links": 6, "new\nfolder": 2}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("sizes = %v, %v, want %v", got, err, want)
	}
	if got, err = m.FolderSizes(ctx, s, "with space"); err != nil || !maps.Equal(got, map[string]int64{"deep er": 3}) {
		t.Errorf("sizes in a folder = %v, %v", got, err)
	}
	for _, rel := range []string{"direct", "links/up", "missing"} {
		if got, err := m.FolderSizes(ctx, s, rel); err == nil {
			t.Errorf("sizes in %s = %v, want an error", rel, got)
		}
	}
	// Newlines at the end of a name belong to it, and a link to such a folder is still a link.
	run(t, `set -e
cd /data
mkdir -p 'nl/end

/sub
/deep'
printf 123 >'nl/end

/sub
/deep/x'
ln -s 'end

' nl/end`, "run", "--rm", "-i", "--name", s.ID+"-sh", "--network", "none", "-v", s.DataVol+":/data", "--entrypoint", "sh", s.ImageRef(), "-s")
	for rel, want := range map[string]map[string]int64{"nl": {"end\n\n": 3}, "nl/end\n\n": {"sub\n": 3}, "nl/end\n\n/sub\n": {"deep": 3}} {
		if got, err := m.FolderSizes(ctx, s, rel); err != nil || !maps.Equal(got, want) {
			t.Errorf("sizes in %q = %v, %v, want %v", rel, got, err, want)
		}
	}
	if got, err := m.FolderSizes(ctx, s, "nl/end"); err == nil {
		t.Errorf("sizes behind a link to a name with newlines = %v, want an error", got)
	}
	// More folders than are listed, and enough files that the scan can be given up in the middle.
	run(t, "", "run", "--rm", "--name", s.ID+"-sh", "--network", "none", "-v", s.DataVol+":/data", "--entrypoint", "sh", s.ImageRef(), "-c", "cd /data && seq 2000 | xargs mkdir && mkdir 1/big && cd 1/big && seq 300000 | xargs touch")
	got, err = m.FolderSizes(ctx, s, "")
	check(t, err)
	wantListed(t, m, s, got)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.FolderSizes(cctx, s, "")
		done <- err
	}()
	helpers := []string{"ps", "-q", "--filter", "label=" + helperLabel, "--filter", "name=" + s.ID + ".size-"}
	for deadline := time.Now().Add(20 * time.Second); run(t, "", helpers...) == ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no labelled helper was seen")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("a scan that is given up = %v", err)
	}
	if out := run(t, "", "ps", "-aq", "--filter", "name="+s.ID); out != "" {
		t.Errorf("containers are left: %s", out)
	}
	if _, err := m.FolderSizes(ctx, &server.Server{ID: s.ID, DataVol: s.ID + "-none"}, ""); err == nil {
		t.Error("scanned a volume that does not exist")
	}
}
