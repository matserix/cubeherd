package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"
	"unicode/utf8"

	"cubeherd/internal/server"
)

// ScanBudget is how long one request for folder sizes may take, including the wait for a slot.
const ScanBudget = 45 * time.Second

const (
	maxScans     = 2   // scans at a time on this host
	maxScanDepth = 100 // every level keeps a file descriptor open
	scanBatch    = 512 // names read from a folder at once
)

var scanSlots = make(chan struct{}, maxScans)

// FolderSizes adds up the logical size of everything but folders below each folder that List shows for rel; those cut
// off there are not scanned. Symlinks count as themselves, like in List, and are not followed. A folder that could not be read completely is left out, and so are
// those that were not reached in time: a partial sum would look exact.
func (m *Manager) FolderSizes(ctx context.Context, s *server.Server, rel string) (map[string]int64, error) {
	sctx, cancel := context.WithTimeout(ctx, ScanBudget)
	defer cancel()
	select {
	case scanSlots <- struct{}{}:
		defer func() { <-scanSlots }()
	case <-sctx.Done():
		return nil, sctx.Err()
	}
	var sizes map[string]int64
	var err error
	if m.Store.DataDir(s) != "" {
		sizes, err = m.hostFolderSizes(sctx, s, rel)
	} else {
		sizes, err = m.volumeFolderSizes(sctx, s, rel)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && sctx.Err() == nil {
		return nil, err
	}
	return sizes, nil
}

// listedFolders returns the names of the folders that List shows for rel, in the same order.
func (m *Manager) listedFolders(ctx context.Context, s *server.Server, rel string) ([]string, error) {
	entries, _, err := m.List(ctx, s, rel)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Dir && utf8.ValidString(e.Name) { // JSON would replace the bytes, and two names could become one
			names = append(names, e.Name)
		}
	}
	return names, nil
}

func (m *Manager) hostFolderSizes(ctx context.Context, s *server.Server, rel string) (map[string]int64, error) {
	names, err := m.listedFolders(ctx, s, rel)
	if err != nil {
		return nil, err
	}
	dir, err := m.openDataDir(s, rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	sizes := map[string]int64{}
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		if n, err := treeSize(ctx, dir, name, 1); err == nil {
			sizes[name] = n
		}
	}
	return sizes, ctx.Err()
}

// treeSize adds up the folder name inside parent. Each step goes through a file descriptor and never follows a
// symlink (see safefs_unix.go). Entries that disappear meanwhile are fine, any other error is not.
func treeSize(ctx context.Context, parent *os.File, name string, depth int) (total int64, err error) {
	if depth > maxScanDepth {
		return 0, errors.New("folders are nested too deeply")
	}
	dir, err := openSubdir(parent, name)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	err = eachEntry(ctx, dir, func(name string) error {
		size, _, isDir, err := statLeaf(dir, name)
		if err == nil && isDir {
			size, err = treeSize(ctx, dir, name, depth+1)
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		total += size
		return err
	})
	return total, err
}

// eachEntry calls fn with the names in dir until it fails or ctx ends. It reads them in batches: a folder can hold
// any number of files.
func eachEntry(ctx context.Context, dir *os.File, fn func(name string) error) error {
	for {
		names, err := dir.Readdirnames(scanBatch)
		for _, n := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := fn(n); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// volumeScript scans the folders $2, $3, … in the folder $1. It prints, each with a NUL at the end, "D<name>" for a folder, the sizes of what is in it, and "E<exit
// code of find>". A symlink anywhere in $1 makes it fail. The x
// keeps $() from stripping newlines at the end of the path.
const volumeScript = `cd -P "/data/$1" && [ "$(pwd -P && echo x)" = "/data${1:+/$1}
x" ] || exit 1
shift
for d do
	[ -d "./$d" ] && [ ! -L "./$d" ] || continue
	printf 'D%s\0' "$d"
	find "./$d" -ignore_readdir_race ! -type d -printf '%s\0' 2>/dev/null
	printf 'E%s\0' $?
done
exit 0`

// volumeFolderSizes scans in a helper container, even while the server runs: unlike a command inside the server's
// container it can be ended, and it sees the data read-only.
func (m *Manager) volumeFolderSizes(ctx context.Context, s *server.Server, rel string) (map[string]int64, error) {
	mount, err := m.moveMount(ctx, s, true)
	if err != nil {
		return nil, err
	}
	// After moveMount: List would create a missing volume.
	names, err := m.listedFolders(ctx, s, rel)
	if err != nil {
		return nil, err
	}
	sum := folderSum{sizes: map[string]int64{}}
	task := fmt.Sprintf("size-%d", time.Now().UnixNano())
	command := append([]string{"nice", "-n", "19", "sh", "-c", volumeScript, "sh", rel}, names...)
	err = m.moveHelper(ctx, s, task, s.ImageRef(), mount, nil, &sum, command...)
	return sum.sizes, err
}

// folderSum reads the output of volumeScript.
type folderSum struct {
	sizes map[string]int64
	buf   []byte // an unfinished record
	name  string
	total int64
}

func (f *folderSum) Write(p []byte) (int, error) {
	f.buf = append(f.buf, p...)
	rest := f.buf
	for {
		rec, after, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			break
		}
		rest = after
		if err := f.record(string(rec)); err != nil {
			return 0, err
		}
	}
	f.buf = append(f.buf[:0], rest...)
	return len(p), nil
}

func (f *folderSum) record(r string) error {
	switch {
	case r != "" && r[0] == 'D':
		f.name, f.total = r[1:], 0
	case r == "E0":
		f.sizes[f.name] = f.total
	case r != "" && r[0] == 'E': // find could not read everything
	default:
		n, err := strconv.ParseInt(r, 10, 64)
		if err != nil {
			return fmt.Errorf("unexpected output %q", r)
		}
		f.total += n
	}
	return nil
}
