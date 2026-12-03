package main

// The host's robot.json and its history (web/VISION.md, "How a change reaches
// the robot" and "Versions and rollback"):
//
//	<dir>/robot.json                      in use
//	<dir>/robot.release.json              the release's defaults (as deployed)
//	<dir>/web-settings.json               what people changed: path -> value
//	<dir>/versions/robot.<UTC>.json       every robot.json that was replaced
//	<dir>/versions/robot.<UTC>.meta.json  who replaced it, why, and when
//	<dir>/.lock                           held (flock) by whoever is changing them
//
// robot.json is always built as the release's defaults plus web-settings.json:
// nothing outside the managed settings ever comes from the robot.json in use,
// so a hand edit (or a tampered file) is not carried forward. Every
// replacement is checked with the robot's own binary first, then the old file
// is kept in versions/ and the new one renamed into place.
//
// The site and `pool-web render` (run by deploys) are separate processes; the
// flock on .lock keeps them from interleaving.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	robotFile    = "robot.json"
	releaseFile  = "robot.release.json"
	overlayFile  = "web-settings.json"
	versionsDir  = "versions"
	lockFile     = ".lock"
	versionStamp = "20060102T150405Z"
)

// Meta describes the replacement of one robot.json version.
type Meta struct {
	Version    string   `json:"version"`     // the file it describes (robot.<UTC>.json)
	ReplacedAt string   `json:"replaced_at"` // RFC 3339
	By         string   `json:"by"`          // user email, or "deploy"
	Reason     string   `json:"reason"`      // what replaced it
	Release    string   `json:"release,omitempty"`
	Changes    []Change `json:"changes,omitempty"` // this version -> its replacement
}

// Change is one managed setting that differs between two versions.
type Change struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Path  string `json:"path"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// Store manages robot.json on the host.
type Store struct {
	dir      string
	robotBin string // gorai-pool, for validate and check-config ("" = skip)
	now      func() time.Time
	mu       sync.Mutex
}

func newStore(dir, robotBin string) *Store {
	return &Store{dir: dir, robotBin: robotBin, now: time.Now}
}

func (s *Store) file(name string) string { return filepath.Join(s.dir, name) }

// lock takes the store for a change: the in-process mutex and the flock other
// processes (a deploy's render) respect. The returned func releases both.
func (s *Store) lock() (func(), error) {
	s.mu.Lock()
	f, err := os.OpenFile(s.file(lockFile), os.O_CREATE|os.O_RDWR, 0o664)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		s.mu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			f.Close()
			s.mu.Unlock()
		})
	}, nil
}

func readDoc(file string) (*node, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	n, err := parseDoc(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return n, nil
}

// Current is the robot.json in use.
func (s *Store) Current() (*node, error) { return readDoc(s.file(robotFile)) }

// base is the release's defaults. Before the first deploy that writes them,
// the robot.json in use is kept as robot.release.json and stands in. Caller
// holds the lock.
func (s *Store) base() (*node, error) {
	n, err := readDoc(s.file(releaseFile))
	if errors.Is(err, os.ErrNotExist) {
		b, rerr := os.ReadFile(s.file(robotFile))
		if rerr != nil {
			return nil, rerr
		}
		if werr := writeAtomic(s.file(releaseFile), b, 0o664); werr != nil {
			return nil, werr
		}
		return parseDoc(b)
	}
	return n, err
}

func (s *Store) overlay() (map[string]any, error) {
	b, err := os.ReadFile(s.file(overlayFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", overlayFile, err)
	}
	return m, nil
}

func overlayBytes(m map[string]any) []byte {
	b, _ := json.MarshalIndent(m, "", "  ")
	return append(b, '\n')
}

// build is the release's defaults with the overlay on top. Overlay entries
// that are not managed settings, or whose component/service the release does
// not have, are dropped (and returned). The overlay is pruned of values equal
// to the release's.
func build(base *node, ov map[string]any) (doc *node, dropped []string) {
	doc = base.clone()
	keys := make([]string, 0, len(ov))
	for k := range ov {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		pp, err := parsePath(k)
		if err != nil || settingForPath(pp) == nil || !doc.put(pp, ov[k]) {
			dropped = append(dropped, k)
			delete(ov, k)
			continue
		}
		if bv, ok := base.lookup(pp); ok && same(bv, ov[k]) {
			delete(ov, k)
		}
	}
	return doc, dropped
}

// pending is a checked replacement of robot.json, not yet in place.
type pending struct {
	s       *Store
	tmp     string
	meta    Meta
	ov      map[string]any // the overlay that goes with it
	release []byte         // non-nil: robot.release.json to write with it (Render)
	old     *node          // the robot.json it replaces
}

// prepare writes doc next to robot.json and checks it with the robot binary.
// Caller holds the lock.
func (s *Store) prepare(ctx context.Context, doc *node, meta Meta, ov map[string]any) (*pending, error) {
	f, err := os.CreateTemp(s.dir, ".robot.*.json")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	_, werr := f.Write(doc.marshal())
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp)
		return nil, errors.Join(werr, cerr)
	}
	_ = os.Chmod(tmp, 0o664)
	if err := s.check(ctx, tmp); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	old, _ := s.Current()
	return &pending{s: s, tmp: tmp, meta: meta, ov: ov, old: old}, nil
}

// check runs gorai-pool validate and check-config on file.
func (s *Store) check(ctx context.Context, file string) error {
	if s.robotBin == "" {
		return nil
	}
	for _, args := range [][]string{{"validate", file}, {"check-config", file}} {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		out, err := exec.CommandContext(cctx, s.robotBin, args...).CombinedOutput()
		cancel()
		if err != nil {
			return fmt.Errorf("the robot rejects this: %s", lastLines(string(out), 3))
		}
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " ")
}

func (p *pending) abort() { os.Remove(p.tmp) }

// commit puts the new robot.json in place, with everything that goes with it,
// or leaves things as they were. Order: keep the old robot.json in versions/
// (with its meta), write the overlay and the release file, then rename the
// new robot.json into place; if that last step fails, the overlay and release
// file are put back. Caller holds the lock.
func (p *pending) commit() (string, error) {
	s := p.s
	if err := os.MkdirAll(s.file(versionsDir), 0o775); err != nil {
		p.abort()
		return "", err
	}
	_ = os.Chmod(s.file(versionsDir), 0o775|os.ModeSetgid) // group-writable whatever the umask
	name := ""
	var vpath, mpath string
	if _, err := os.Stat(s.file(robotFile)); err == nil {
		name = s.versionName()
		p.meta.Version = name
		p.meta.ReplacedAt = s.now().UTC().Format(time.RFC3339)
		vpath = filepath.Join(s.dir, versionsDir, name)
		mpath = filepath.Join(s.dir, versionsDir, strings.TrimSuffix(name, ".json")+".meta.json")
		mb, _ := json.MarshalIndent(p.meta, "", "  ")
		if err := writeAtomic(mpath, append(mb, '\n'), 0o664); err != nil {
			p.abort()
			return "", err
		}
		// A hard link, so robot.json never goes missing: the rename below
		// replaces the name, the version keeps the old file.
		if err := os.Link(s.file(robotFile), vpath); err != nil {
			b, rerr := os.ReadFile(s.file(robotFile))
			if rerr != nil || os.WriteFile(vpath, b, 0o664) != nil {
				os.Remove(mpath)
				p.abort()
				return "", fmt.Errorf("keep the old robot.json: %v", err)
			}
		}
	}
	undoVersion := func() {
		if name != "" {
			os.Remove(vpath)
			os.Remove(mpath)
		}
	}
	oldOverlay, ovErr := os.ReadFile(s.file(overlayFile))
	if err := writeAtomic(s.file(overlayFile), overlayBytes(p.ov), 0o664); err != nil {
		undoVersion()
		p.abort()
		return "", fmt.Errorf("save %s: %w", overlayFile, err)
	}
	restoreOverlay := func() {
		if ovErr == nil {
			_ = writeAtomic(s.file(overlayFile), oldOverlay, 0o664)
		} else {
			os.Remove(s.file(overlayFile))
		}
	}
	var oldRelease []byte
	relErr := os.ErrNotExist
	if p.release != nil {
		oldRelease, relErr = os.ReadFile(s.file(releaseFile))
		if err := writeAtomic(s.file(releaseFile), p.release, 0o664); err != nil {
			restoreOverlay()
			undoVersion()
			p.abort()
			return "", fmt.Errorf("save %s: %w", releaseFile, err)
		}
	}
	if err := os.Rename(p.tmp, s.file(robotFile)); err != nil {
		if p.release != nil && relErr == nil {
			_ = writeAtomic(s.file(releaseFile), oldRelease, 0o664)
		}
		restoreOverlay()
		undoVersion()
		p.abort()
		return "", err
	}
	return name, nil
}

// versionName is robot.<UTC>.json, never one that exists already.
func (s *Store) versionName() string {
	base := "robot." + s.now().UTC().Format(versionStamp)
	name := base + ".json"
	for i := 2; ; i++ {
		if _, err := os.Stat(filepath.Join(s.dir, versionsDir, name)); errors.Is(err, os.ErrNotExist) {
			return name
		}
		name = fmt.Sprintf("%s-%d.json", base, i)
	}
}

func writeAtomic(file string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(f.Name())
		return errors.Join(werr, cerr)
	}
	_ = os.Chmod(f.Name(), mode)
	if err := os.Rename(f.Name(), file); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}

// same compares two JSON-able values.
func same(a, b any) bool {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb)
}

// Prepare checks robot.json with the given values set (the release's defaults,
// the overlay, these values), and the overlay that goes with it. The caller
// sends any live command, then commits or aborts, then calls the returned
// unlock (the store stays locked until then).
func (s *Store) Prepare(ctx context.Context, values map[path]any, by, reason string) (*pending, []Change, func(), error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, nil, func() {}, err
	}
	fail := func(err error) (*pending, []Change, func(), error) { unlock(); return nil, nil, func() {}, err }
	cur, err := s.Current()
	if err != nil {
		return fail(err)
	}
	base, err := s.base()
	if err != nil {
		return fail(err)
	}
	ov, err := s.overlay()
	if err != nil {
		return fail(err)
	}
	for pp, v := range values {
		if base.attrs(pp.unit) == nil {
			return fail(fmt.Errorf("robot.json has no %q to change", pp.unit))
		}
		ov[pp.String()] = v
	}
	doc, _ := build(base, ov)
	changes := diff(cur, doc)
	if len(changes) == 0 {
		return fail(errNoChange)
	}
	pend, err := s.prepare(ctx, doc, Meta{By: by, Reason: reason, Release: s.release(), Changes: changes}, ov)
	if err != nil {
		return fail(err)
	}
	return pend, changes, unlock, nil
}

var errNoChange = errors.New("no change")

func (s *Store) release() string {
	b, err := os.ReadFile(s.file("VERSION"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// diff lists the managed settings that differ between two documents.
func diff(a, b *node) []Change {
	var out []Change
	for _, st := range catalog {
		for _, pp := range st.Paths {
			av, _ := a.lookup(pp)
			bv, _ := b.lookup(pp)
			if !same(av, bv) {
				out = append(out, Change{Key: st.Key, Label: st.Label, Path: pp.String(), From: st.describe(av), To: st.describe(bv)})
			}
		}
	}
	return out
}

// Render builds robot.json from a release's robot.json (newBase) and the
// overlay, keeping the release's file as robot.release.json: what a deploy
// runs. Overlay entries whose component/service the release no longer has are
// reported and dropped. by/reason go in the version's meta. Nothing is
// written unless the result passes the robot's checks.
func (s *Store) Render(ctx context.Context, newBase []byte, by, reason string) (version string, dropped []string, err error) {
	unlock, err := s.lock()
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	base, err := parseDoc(newBase)
	if err != nil {
		return "", nil, fmt.Errorf("release robot.json: %w", err)
	}
	ov, err := s.overlay()
	if err != nil {
		return "", nil, err
	}
	doc, dropped := build(base, ov)
	var changes []Change
	if cur, err := s.Current(); err == nil {
		changes = diff(cur, doc)
	}
	pend, err := s.prepare(ctx, doc, Meta{By: by, Reason: reason, Release: s.release(), Changes: changes}, ov)
	if err != nil {
		return "", dropped, err
	}
	// Unchanged robot.json: no new version, just the release file and overlay.
	if cur, err := os.ReadFile(s.file(robotFile)); err == nil {
		if nb, err := os.ReadFile(pend.tmp); err == nil && bytes.Equal(cur, nb) {
			pend.abort()
			if err := writeAtomic(s.file(overlayFile), overlayBytes(ov), 0o664); err != nil {
				return "", dropped, err
			}
			return "", dropped, writeAtomic(s.file(releaseFile), newBase, 0o664)
		}
	}
	pend.release = newBase
	version, err = pend.commit()
	return version, dropped, err
}

// Version is one kept robot.json, for the History list.
type Version struct {
	Meta
	Changes []Change `json:"changes"` // this version -> the one in use
}

// Versions lists the kept versions, newest first, each with how it differs
// from the robot.json in use (robot on/off left out: a restore keeps it).
func (s *Store) Versions(limit int) ([]Version, error) {
	cur, err := s.Current()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.file(versionsDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "robot.") && strings.HasSuffix(n, ".json") && !strings.HasSuffix(n, ".meta.json") {
			names = append(names, n)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	if limit > 0 && len(names) > limit {
		names = names[:limit]
	}
	var out []Version
	for _, n := range names {
		v := Version{Meta: Meta{Version: n}}
		if b, err := os.ReadFile(filepath.Join(s.dir, versionsDir, strings.TrimSuffix(n, ".json")+".meta.json")); err == nil {
			_ = json.Unmarshal(b, &v.Meta)
			v.Version = n
		}
		if doc, err := readDoc(filepath.Join(s.dir, versionsDir, n)); err == nil {
			for _, c := range diff(cur, doc) {
				if st := settingByKey(c.Key); st == nil || !st.NoRestore {
					v.Changes = append(v.Changes, c)
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// validVersion keeps a name from the browser inside versions/.
func validVersion(name string) bool {
	return strings.HasPrefix(name, "robot.") && strings.HasSuffix(name, ".json") &&
		!strings.HasSuffix(name, ".meta.json") && !strings.ContainsAny(name, "/\\") && !strings.Contains(name, "..")
}

// PrepareRestore puts the managed settings of a kept version back: the
// release's defaults plus that version's differences from them. Settings
// marked NoRestore (robot on/off) keep their current value, and wiring always
// comes from the current release. Returns with the store locked, like Prepare.
func (s *Store) PrepareRestore(ctx context.Context, name, by string) (*pending, []Change, []string, func(), error) {
	if !validVersion(name) {
		return nil, nil, nil, func() {}, fmt.Errorf("no such version")
	}
	unlock, err := s.lock()
	if err != nil {
		return nil, nil, nil, func() {}, err
	}
	fail := func(err error) (*pending, []Change, []string, func(), error) {
		unlock()
		return nil, nil, nil, func() {}, err
	}
	old, err := readDoc(filepath.Join(s.dir, versionsDir, name))
	if err != nil {
		return fail(fmt.Errorf("no such version"))
	}
	cur, err := s.Current()
	if err != nil {
		return fail(err)
	}
	base, err := s.base()
	if err != nil {
		return fail(err)
	}
	curOv, err := s.overlay()
	if err != nil {
		return fail(err)
	}
	ov := map[string]any{}
	var skipped []string
	for _, pp := range managedPaths() {
		if st := settingForPath(pp); st != nil && st.NoRestore {
			if v, ok := curOv[pp.String()]; ok {
				ov[pp.String()] = v
			}
			continue
		}
		v, ok := old.lookup(pp)
		if !ok {
			continue // the old version used the default
		}
		if base.attrs(pp.unit) == nil {
			skipped = append(skipped, pp.String())
			continue
		}
		ov[pp.String()] = v
	}
	doc, _ := build(base, ov)
	changes := diff(cur, doc)
	if len(changes) == 0 {
		return fail(errNoChange)
	}
	pend, err := s.prepare(ctx, doc, Meta{By: by, Reason: "restore " + name, Release: s.release(), Changes: changes}, ov)
	if err != nil {
		return fail(err)
	}
	return pend, changes, skipped, unlock, nil
}

// Values returns the current value of every managed setting (nil = absent).
func (s *Store) Values() (map[string]any, error) {
	cur, err := s.Current()
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, st := range catalog {
		v, _ := cur.lookup(st.Paths[0])
		out[st.Key] = v
	}
	return out, nil
}
