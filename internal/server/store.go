package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Store keeps one folder per server under <root>/servers/<id>.
type Store struct {
	root string
	mu   sync.RWMutex
}

// MoveMarker is the file that marks servers/<id> as staged by a move to this node. It holds the id of the move.
// Files whose names start with it belong to the staging too.
const MoveMarker = ".cubeherd-move"

var ErrNotFound = errors.New("Server nicht gefunden")

// ErrMoving is returned for a server that is locked by a move (see Move).
var ErrMoving = errors.New("Dieser Server zieht auf einen anderen Node um oder ist schon umgezogen und deshalb gesperrt")

func NewStore(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "servers"), 0o755); err != nil {
		return nil, err
	}
	return &Store{root: abs}, nil
}

func (st *Store) Root() string             { return st.root }
func (st *Store) Dir(id string) string     { return filepath.Join(st.root, "servers", id) }
func (st *Store) defPath(id string) string { return filepath.Join(st.Dir(id), "cubeherd.json") }

// DataDir is the host path mounted at /data ("" when the data lives in a Docker volume).
func (st *Store) DataDir(s *Server) string {
	if s.DataVol != "" {
		return ""
	}
	if s.DataDir != "" {
		return s.DataDir
	}
	return filepath.Join(st.Dir(s.ID), "data")
}

// List returns all servers. A folder whose definition cannot be read is left out.
func (st *Store) List() ([]*Server, error) { return st.list(false) }

// ListStrict is List, but it fails if a definition exists and cannot be read.
func (st *Store) ListStrict() ([]*Server, error) { return st.list(true) }

func (st *Store) list(strict bool) ([]*Server, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	entries, err := os.ReadDir(filepath.Join(st.root, "servers"))
	if err != nil {
		return nil, err
	}
	var out []*Server
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s, err := st.read(e.Name())
		if err != nil {
			if strict && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			continue // half-written or foreign folder
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (st *Store) Get(id string) (*Server, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.read(id)
}

func (st *Store) read(id string) (*Server, error) {
	if id == "" || strings.ContainsAny(id, `/\.`) {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(st.defPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var s Server
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	return &s, nil
}

func (st *Store) Exists(id string) bool {
	_, err := os.Stat(st.Dir(id))
	return err == nil
}

// Save writes the definition and regenerates compose.yml. It never touches the move lock: a locked definition is
// not replaced (ErrMoving), and a Move in s, which may be an old copy, is not stored. A folder that a move staged is
// refused too, see SaveStaged.
func (st *Store) Save(s *Server, g Globals) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := os.Lstat(filepath.Join(st.Dir(s.ID), MoveMarker)); err == nil {
		return ErrMoving
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stored, err := st.read(s.ID)
	switch {
	case errors.Is(err, ErrNotFound): // a new server
	case err != nil:
		return err // it may have been locked
	case stored.Move != nil:
		return ErrMoving
	}
	if s.Move != nil {
		c := *s
		c.Move = nil
		s = &c
	}
	return st.save(s, g)
}

// tmpDir is where servers/<id> is put together and where its rest is deleted. A crash may leave it behind; the next
// use clears it. No id has a dot, so it is never a server.
func (st *Store) tmpDir(id string) string {
	return filepath.Join(st.root, "servers", ".cubeherd-tmp-"+id)
}

// Stage creates servers/<id> for a move, with the given files (the marker among them) and an empty data folder. It
// fails with os.ErrExist if there is a folder already. The folder appears complete or not at all.
func (st *Store) Stage(id string, files map[string]string) error {
	if id == "" || strings.ContainsAny(id, `/\.`) {
		return ErrNotFound
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	// A rename would replace an empty folder. Everything in this process creates folders under the same lock.
	if _, err := os.Lstat(st.Dir(id)); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := st.tmpDir(id)
	if err := os.RemoveAll(tmp); err != nil {
		return err // left by a crash
	}
	err := os.MkdirAll(filepath.Join(tmp, "data"), 0o755)
	for n, content := range files {
		if err == nil {
			err = os.WriteFile(filepath.Join(tmp, n), []byte(content), 0o600)
		}
	}
	if err == nil {
		err = os.Rename(tmp, st.Dir(id))
	}
	if err != nil {
		os.RemoveAll(tmp)
	}
	return err
}

// SaveStaged stores the definition of a server in the folder that move staged. It has none so far.
func (st *Store) SaveStaged(s *Server, move string, g Globals) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := os.ReadFile(filepath.Join(st.Dir(s.ID), MoveMarker))
	if err != nil {
		return err
	}
	if _, err := st.read(s.ID); string(b) != move || !errors.Is(err, ErrNotFound) {
		return ErrMoving
	}
	return st.save(s, g)
}

// Update changes the stored definition in one step, so changes saved in the meantime are kept. It also works on a
// locked server and is the only way to set, change or remove Move. change runs under the Store's lock.
func (st *Store) Update(id string, g Globals, change func(*Server)) (*Server, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s, err := st.read(id)
	if err != nil {
		return nil, err
	}
	change(s)
	return s, st.save(s, g)
}

func (st *Store) save(s *Server, g Globals) error {
	dir := st.Dir(s.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if s.DataDir == "" && s.DataVol == "" {
		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(st.defPath(s.ID), b, 0o600); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, "compose.yml"), []byte(Compose(s, g)), 0o600)
}

// RemoveDir deletes the server folder. It fails with a permission error when the
// container wrote files as another user; callers fall back to removing via Docker.
func (st *Store) RemoveDir(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if id == "" || strings.ContainsAny(id, `/\.`) {
		return ErrNotFound
	}
	dir := st.Dir(id)
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return os.Remove(dir) // what the link points to is not ours
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	// What identifies the folder goes last: if anything else cannot be removed, the removal can be repeated.
	for _, e := range entries {
		if n := e.Name(); n == "cubeherd.json" || strings.HasPrefix(n, MoveMarker) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	// Definition and marker disappear together, so not even a crash turns one kind of folder into another.
	tmp := st.tmpDir(id)
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.Rename(dir, tmp); err != nil {
		return err
	}
	return os.RemoveAll(tmp)
}

// RemoveDefinition keeps data but deletes the definition, so the folder can be imported again.
func (st *Store) RemoveDefinition(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := os.Remove(st.defPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(st.Dir(id), st.Dir(id)+".removed")
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
