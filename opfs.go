//go:build js && wasm

package flob

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"sync"
	"syscall/js"
	"time"
)

// The layout this file reads and writes is opfs.md's.

var (
	_ Stores     = (*OpfsStores)(nil)
	_ Namespacer = (*OpfsStores)(nil)
	_ Reclaimer  = (*OpfsStores)(nil)
	_ Store      = (*OpfsStore)(nil)
	_ Linker     = (*OpfsStore)(nil)
	_ PoolLinker = (*OpfsStore)(nil)
	_ Walker     = (*OpfsStore)(nil)
)

// ErrOpfsInUse is what [NewOpfsStores] answers when another opener -- in this
// worker, another worker or another tab of the origin -- holds the directory.
var ErrOpfsInUse = errors.New("opfs: the directory is held by another opener")

var errOpfsClosed = errors.New("opfs: stores closed")

// opfsChunk is how many bytes cross between Go memory and a JS Uint8Array at
// once, in Add and in a reader: the most either holds of a blob.
const opfsChunk = 1 << 20

// opfsHook, when set by a test, is called at the named points of an Add's
// publication: "data" once the bytes are flushed and verified, "record" once
// the blob record is written, before the reference marker.
var opfsHook func(point string)

// OpfsStores is a [Stores] over a directory of the Origin Private File System,
// for a program compiled to js/wasm that runs in a dedicated worker: it uses
// synchronous access handles, which browsers offer only there.
//
// One opener holds the directory at a time, through an access handle on its
// LOCK file; a second one is [ErrOpfsInUse]. The holder is the only writer, so
// erasing the last reference to a blob removes its bytes at once, and
// [OpfsStores.Reclaim] has only what a terminated worker left to take. Opening
// sweeps that too.
//
// Each method awaits promises of the File System API by blocking its goroutine
// on a channel, so it must not be called synchronously from a js.FuncOf
// callback; call it from a goroutine, as for net/http in js/wasm. An OPFS call
// once started runs to its end: a canceled context is seen between calls.
//
// The layout is opfs.md's: the bytes once, under a name of their own, a record
// under the digest that is written only once they are whole and verified, and
// a reference marker per store.
type OpfsStores struct {
	root js.Value
	lock js.Value

	ss sync.Map // map[string]*OpfsStore

	mu      sync.Mutex
	closed  bool
	dirs    map[string]js.Value  // directory handles by path below root, e.g. "refs/a/sha256"
	data    map[string]*opfsData // data files open for reading, by name
	writing map[string]struct{}  // data files an Add is writing, by name
	spaces  map[string]struct{}  // namespace segments under refs/
}

// NewOpfsStores opens the directory at root, a slash-separated path below the
// origin's OPFS root ("" is the root itself), creating it if it is missing,
// and takes it for this opener until [OpfsStores.Close].
//
// It sweeps what a terminated owner left: a blob's bytes whose record was
// never written, a record or marker that was never finished, a blob no store
// references. A worker that is terminated releases its hold a moment later,
// so an opener that follows one may see [ErrOpfsInUse] briefly and try again.
func NewOpfsStores(ctx context.Context, root string) (*OpfsStores, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := opfsAwaitCall(js.Global().Get("navigator").Get("storage"), "getDirectory")
	if err != nil {
		return nil, fmt.Errorf("opfs: storage root: %w", err)
	}
	for _, name := range strings.Split(root, "/") {
		if name == "" {
			continue
		}
		if dir, err = opfsDir(dir, name, true); err != nil {
			return nil, fmt.Errorf("opfs: %q: %w", root, err)
		}
	}

	lock, err := opfsAwaitCall(dir, "getFileHandle", "LOCK", opfsCreate)
	if err == nil {
		lock, err = opfsAwaitCall(lock, "createSyncAccessHandle")
	}
	if err != nil {
		if opfsErrorName(err) == "NoModificationAllowedError" {
			return nil, ErrOpfsInUse
		}
		return nil, fmt.Errorf("opfs: lock: %w", err)
	}

	s := &OpfsStores{
		root:    dir,
		lock:    lock,
		dirs:    map[string]js.Value{"": dir},
		data:    map[string]*opfsData{},
		writing: map[string]struct{}{},
		spaces:  map[string]struct{}{},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range []string{"blob", "refs", "data"} {
		if _, err := s.dir(true, name); err != nil {
			s.closeLocked()
			return nil, err
		}
	}
	if _, err := s.sweep(ctx); err != nil {
		s.closeLocked()
		return nil, err
	}
	return s, nil
}

// Close releases the directory, and any blob still open for reading with it.
func (s *OpfsStores) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *OpfsStores) closeLocked() error {
	if s.closed {
		return nil
	}
	s.closed = true
	for name, d := range s.data {
		opfsCall(d.h, "close")
		delete(s.data, name)
	}
	_, err := opfsCall(s.lock, "close")
	return err
}

func (s *OpfsStores) Use(id string) Store {
	v, _ := s.ss.LoadOrStore(id, &OpfsStore{g: s, id: id, seg: namespaceSegment(id)})
	return v.(*OpfsStore)
}

// OpfsStore is one namespace of an [OpfsStores].
type OpfsStore struct {
	g   *OpfsStores
	id  string
	seg string
}

// lockFor takes the pool's lock for one operation; every file but a blob's
// bytes is read and written under it.
func (s *OpfsStores) lockFor(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errOpfsClosed
	}
	return s.mu.Unlock, nil
}

// dir answers the directory at the path below root, from the cache once it is
// known: the store never removes a directory.
func (s *OpfsStores) dir(create bool, path ...string) (js.Value, error) {
	key := strings.Join(path, "/")
	if d, ok := s.dirs[key]; ok {
		return d, nil
	}
	parent, err := s.dir(create, path[:len(path)-1]...)
	if err != nil {
		return js.Value{}, err
	}
	d, err := opfsDir(parent, path[len(path)-1], create)
	if err != nil {
		return js.Value{}, err
	}
	s.dirs[key] = d
	return d, nil
}

func (s *OpfsStores) refDir(seg string, algo string, create bool) (js.Value, error) {
	d, err := s.dir(create, "refs", seg, algo)
	if err == nil && create {
		s.spaces[seg] = struct{}{}
	}
	return d, err
}

// opfsRef is one line of a reference marker.
type opfsRef struct {
	Added  string `json:"added"`
	Size   int64  `json:"size"`
	Labels Labels `json:"labels,omitempty"`
}

func (r *opfsRef) valid() bool {
	_, err := time.Parse(time.RFC3339Nano, r.Added)
	return err == nil && r.Size >= 0
}

func (r *opfsRef) added() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, r.Added)
	return t
}

// opfsBlob is the line of a blob record.
type opfsBlob struct {
	Size int64  `json:"size"`
	Data string `json:"data"`
}

func (b *opfsBlob) valid() bool {
	return b.Size >= 0 && opfsDataName(b.Data)
}

func opfsDataName(name string) bool {
	if len(name) != 32 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// opfsLine encodes v as one line of a record file.
func opfsLine(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic(err) // records hold strings and integers only
	}
	return b.Bytes()
}

// opfsLast answers the last line of content that is terminated by a newline
// and holds a valid record, and where the complete lines end. Whatever follows
// the last newline is a line whose writing was cut short. Each line is decoded
// on its own: a later line that is rejected leaves nothing in the one taken.
func opfsLast[T any, P interface {
	*T
	valid() bool
}](content []byte) (rec T, end int, ok bool) {
	end = bytes.LastIndexByte(content, '\n') + 1
	lines := content[:end]
	for len(lines) > 0 {
		i := bytes.LastIndexByte(lines[:len(lines)-1], '\n') + 1
		var line T
		if err := json.Unmarshal(lines[i:len(lines)-1], &line); err == nil && P(&line).valid() {
			return line, end, true
		}
		lines = lines[:i]
	}
	return rec, end, false
}

// opfsAbsent reports whether err, from looking up an entry to read it, says
// the entry is not there: nothing is under the name, or an entry of the other
// kind is -- a directory where a file is expected, or the reverse -- which a
// reader ignores (opfs.md).
func opfsAbsent(err error) bool {
	return errors.Is(err, ErrNotExist) || opfsErrorName(err) == "TypeMismatchError"
}

func (s *OpfsStores) readRef(seg string, d Digest) (opfsRef, bool, error) {
	var r opfsRef
	dir, err := s.refDir(seg, string(d.Algorithm()), false)
	if opfsAbsent(err) {
		return r, false, nil
	} else if err != nil {
		return r, false, err
	}
	content, err := opfsReadFile(dir, d.Encoded())
	if opfsAbsent(err) {
		return r, false, nil
	} else if err != nil {
		return r, false, err
	}
	r, _, ok := opfsLast[opfsRef](content)
	return r, ok, nil
}

func (s *OpfsStores) readBlob(d Digest) (opfsBlob, bool, error) {
	var b opfsBlob
	dir, err := s.dir(false, "blob", string(d.Algorithm()))
	if opfsAbsent(err) {
		return b, false, nil
	} else if err != nil {
		return b, false, err
	}
	content, err := opfsReadFile(dir, d.Encoded())
	if opfsAbsent(err) {
		return b, false, nil
	} else if err != nil {
		return b, false, err
	}
	b, _, ok := opfsLast[opfsBlob](content)
	return b, ok, nil
}

// writeRef writes a new reference marker, replacing an unfinished one.
func (s *OpfsStores) writeRef(seg string, d Digest, r opfsRef) error {
	dir, err := s.refDir(seg, string(d.Algorithm()), true)
	if err != nil {
		return err
	}
	return opfsWriteFile(dir, d.Encoded(), opfsLine(r))
}

func (s *OpfsStores) writeBlob(d Digest, b opfsBlob) error {
	dir, err := s.dir(true, "blob", string(d.Algorithm()))
	if err != nil {
		return err
	}
	return opfsWriteFile(dir, d.Encoded(), opfsLine(b))
}

// referenced answers whether any store has a marker for d, finished or not.
func (s *OpfsStores) referenced(d Digest) (bool, error) {
	for seg := range s.spaces {
		dir, err := s.refDir(seg, string(d.Algorithm()), false)
		if opfsAbsent(err) {
			continue
		} else if err != nil {
			return false, err
		}
		if _, err := opfsAwaitCall(dir, "getFileHandle", d.Encoded()); err == nil {
			return true, nil
		} else if !opfsAbsent(err) {
			return false, err
		}
	}
	return false, nil
}

// dropBlob removes d's record and then its bytes: without the record, the
// bytes are no blob, whatever is left of them.
func (s *OpfsStores) dropBlob(d Digest) (bool, error) {
	b, ok, err := s.readBlob(d)
	if err != nil {
		return false, err
	}
	dir, err := s.dir(false, "blob", string(d.Algorithm()))
	if opfsAbsent(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := opfsRemove(dir, d.Encoded()); err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	return true, s.dropData(b.Data)
}

// dropData removes a data file, or, while a reader has it open, has the last
// reader to close remove it.
func (s *OpfsStores) dropData(name string) error {
	if d, ok := s.data[name]; ok {
		d.doomed = true
		return nil
	}
	dir, err := s.dir(false, "data")
	if err != nil {
		return err
	}
	return opfsRemove(dir, name)
}

func (s *OpfsStore) Add(ctx context.Context, m Meta, r io.Reader) (Meta, error) {
	algo := Canonical
	if m.Digest != "" {
		d, err := m.Digest.Sanitize()
		if err != nil {
			return m, err
		}
		m.Digest = d
		algo = d.Algorithm()

		unlock, err := s.g.lockFor(ctx)
		if err != nil {
			return m, err
		}
		_, ok, err := s.g.readRef(s.seg, d)
		unlock()
		if err != nil {
			return m, err
		}
		if ok {
			return m, ErrAlreadyExists
		}
	}

	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return m, err
	}
	name := hex.EncodeToString(id[:])

	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return m, err
	}
	dataDir, err := s.g.dir(true, "data")
	if err == nil {
		s.g.writing[name] = struct{}{}
	}
	unlock()
	if err != nil {
		return m, err
	}
	defer func() {
		s.g.mu.Lock()
		delete(s.g.writing, name)
		s.g.mu.Unlock()
	}()

	// The bytes go to a file of their own name; until a record under the
	// digest names it, it is no blob.
	h := algo.Hash()
	size, err := opfsWriteData(ctx, dataDir, name, io.TeeReader(r, h))
	discard := func() {
		s.g.mu.Lock()
		defer s.g.mu.Unlock()
		if !s.g.closed {
			opfsRemove(dataDir, name)
		}
	}
	if err != nil {
		discard()
		return m, err
	}
	d := Digest(fmt.Sprintf("%s:%x", algo, h.Sum(nil)))
	if m.Digest == "" {
		m.Digest = d
	} else if m.Digest != d {
		discard()
		return m, ErrDigestMismatch
	}
	m.Size = size
	if opfsHook != nil {
		opfsHook("data")
	}

	unlock, err = s.g.lockFor(ctx)
	if err != nil {
		discard()
		return m, err
	}
	defer unlock()
	kept, err := s.publish(m, name)
	if !kept {
		opfsRemove(dataDir, name)
	}
	if err != nil {
		return Meta{Digest: m.Digest}, err
	}
	return m.Clone(), nil
}

// publish makes the verified bytes in the data file name the blob m.Digest,
// unless the pool has it already, and references it from this store. It
// answers whether a record names the data file, which the caller removes
// otherwise.
func (s *OpfsStore) publish(m Meta, name string) (kept bool, err error) {
	d := m.Digest
	if _, ok, err := s.g.readRef(s.seg, d); err != nil {
		return false, err
	} else if ok {
		return false, ErrAlreadyExists
	}
	_, pooled, err := s.g.readBlob(d)
	if err != nil {
		return false, err
	}
	// On failure, the record goes before the caller removes the bytes it
	// may name; unreferenced, it would otherwise wait for a sweep.
	unrecord := func() {
		if dir, err := s.g.dir(false, "blob", string(d.Algorithm())); err == nil {
			opfsRemove(dir, d.Encoded())
		}
	}
	if !pooled {
		if err := s.g.writeBlob(d, opfsBlob{Size: m.Size, Data: name}); err != nil {
			unrecord()
			return false, err
		}
		if opfsHook != nil {
			opfsHook("record")
		}
	}
	ref := opfsRef{Added: opfsNow(), Size: m.Size, Labels: cloneLabels(m.Labels)}
	if err := s.g.writeRef(s.seg, d, ref); err != nil {
		if !pooled {
			unrecord()
		}
		return false, err
	}
	return !pooled, nil
}

func opfsNow() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *OpfsStore) Stat(ctx context.Context, d Digest) (Info, error) {
	d, err := d.Sanitize()
	if err != nil {
		return nil, ErrNotExist
	}
	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r, ok, err := s.g.readRef(s.seg, d)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotExist
	}
	return opfsInfo(d, r), nil
}

func opfsInfo(d Digest, r opfsRef) Info {
	labels := r.Labels
	return NewInfo(d, r.Size, r.added(), func(context.Context) (Labels, error) { return labels, nil })
}

func (s *OpfsStore) Open(ctx context.Context, d Digest) (io.ReadSeekCloser, Info, error) {
	d, err := d.Sanitize()
	if err != nil {
		return nil, nil, ErrNotExist
	}
	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	r, ok, err := s.g.readRef(s.seg, d)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, ErrNotExist
	}
	b, ok, err := s.g.readBlob(d)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, ErrNotExist
	}
	data, err := s.g.openData(b.Data)
	if err != nil {
		return nil, nil, err
	}
	size, err := opfsCall(data.h, "getSize")
	if err != nil {
		s.g.closeData(b.Data, data)
		return nil, nil, err
	}
	if int64(size.Float()) != b.Size {
		s.g.closeData(b.Data, data)
		return nil, nil, fmt.Errorf("opfs: blob %s: %d bytes where its record says %d", d, int64(size.Float()), b.Size)
	}
	r.Size = b.Size
	return &opfsReader{g: s.g, name: b.Data, data: data, size: b.Size}, opfsInfo(d, r), nil
}

func (s *OpfsStore) Label(ctx context.Context, d Digest, labels Labels) error {
	d, err := d.Sanitize()
	if err != nil {
		return ErrNotExist
	}
	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := s.g.refDir(s.seg, string(d.Algorithm()), false)
	if opfsAbsent(err) {
		return ErrNotExist
	} else if err != nil {
		return err
	}
	err = opfsWithFile(dir, d.Encoded(), false, func(h js.Value) error {
		content, err := opfsReadHandle(h)
		if err != nil {
			return err
		}
		r, end, ok := opfsLast[opfsRef](content)
		if !ok {
			return ErrNotExist
		}
		// Appended after the last complete line: cut short, it leaves that
		// line the last one.
		r = opfsRef{Added: opfsNow(), Size: r.Size, Labels: cloneLabels(labels)}
		return opfsWriteHandle(h, int64(end), opfsLine(r))
	})
	if opfsAbsent(err) {
		return ErrNotExist
	}
	return err
}

func (s *OpfsStore) Erase(ctx context.Context, d Digest) error {
	d, err := d.Sanitize()
	if err != nil {
		return nil
	}
	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := s.g.refDir(s.seg, string(d.Algorithm()), false)
	if opfsAbsent(err) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := opfsAwaitCall(dir, "getFileHandle", d.Encoded()); opfsAbsent(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := opfsRemove(dir, d.Encoded()); err != nil {
		return err
	}

	// One opener writes this directory, and it holds the lock: no Add can
	// reference d between the look and the removal.
	if ok, err := s.g.referenced(d); err != nil || ok {
		return err
	}
	_, err = s.g.dropBlob(d)
	return err
}

// Link implements [Linker]: it writes this store's marker for a blob the
// source store references, with the source's labels.
func (s *OpfsStore) Link(ctx context.Context, d Digest, from Store) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := d.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	m := Meta{Digest: d}
	source, ok := unwrapLinkSource(from).(*OpfsStore)
	if !ok || source == nil || source.g != s.g {
		return m, ErrIncompatibleStore
	}
	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return m, err
	}
	defer unlock()
	r, ok, err := s.g.readRef(source.seg, d)
	if err != nil {
		return m, err
	}
	if !ok {
		return m, ErrNotExist
	}
	if _, ok, err := s.g.readRef(s.seg, d); err != nil {
		return m, err
	} else if ok {
		return m, ErrAlreadyExists
	}
	if err := ctx.Err(); err != nil {
		return m, err
	}
	if err := s.g.writeRef(s.seg, d, opfsRef{Added: opfsNow(), Size: r.Size, Labels: r.Labels}); err != nil {
		return m, err
	}
	return Meta{Digest: d, Size: r.Size, Labels: cloneLabels(r.Labels)}, nil
}

// LinkPool implements [PoolLinker]: it writes this store's marker for a blob
// whose record the pool holds. A pool holds a blob only while some store
// references it, or until the next sweep after a terminated Add.
func (s *OpfsStore) LinkPool(ctx context.Context, m Meta) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := m.Digest.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	unlock, err := s.g.lockFor(ctx)
	if err != nil {
		return Meta{Digest: d}, err
	}
	defer unlock()
	b, ok, err := s.g.readBlob(d)
	if err != nil {
		return Meta{Digest: d}, err
	}
	if !ok {
		return Meta{Digest: d}, ErrNotExist
	}
	if _, ok, err := s.g.readRef(s.seg, d); err != nil {
		return Meta{Digest: d}, err
	} else if ok {
		return Meta{Digest: d}, ErrAlreadyExists
	}
	if m.Size > 0 && m.Size != b.Size {
		return Meta{Digest: d}, ErrDigestMismatch
	}
	if err := s.g.writeRef(s.seg, d, opfsRef{Added: opfsNow(), Size: b.Size, Labels: cloneLabels(m.Labels)}); err != nil {
		return Meta{Digest: d}, err
	}
	return Meta{Digest: d, Size: b.Size, Labels: cloneLabels(m.Labels)}, nil
}

// Walk implements [Walker] over this store's markers.
func (s *OpfsStore) Walk(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(nil, err)
			return
		}
		var digests []Digest
		unlock, err := s.g.lockFor(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		digests, err = s.g.markers(s.seg)
		unlock()
		if err != nil {
			yield(nil, err)
			return
		}
		for _, d := range digests {
			unlock, err := s.g.lockFor(ctx)
			if err != nil {
				yield(nil, err)
				return
			}
			r, ok, err := s.g.readRef(s.seg, d)
			unlock()
			if err != nil {
				yield(nil, err)
				return
			}
			if !ok {
				continue
			}
			if !yield(opfsInfo(d, r), nil) {
				return
			}
			if err := ctx.Err(); err != nil {
				yield(nil, err)
				return
			}
		}
	}
}

// markers lists the digests that have a marker file in the namespace, by name.
func (s *OpfsStores) markers(seg string) ([]Digest, error) {
	ns, err := s.dir(false, "refs", seg)
	if opfsAbsent(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	algos, err := opfsList(ns)
	if err != nil {
		return nil, err
	}
	var ds []Digest
	for _, algo := range algos {
		if !algo.dir {
			continue
		}
		dir, err := s.dir(false, "refs", seg, algo.name)
		if err != nil {
			return nil, err
		}
		files, err := opfsList(dir)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if d, ok := opfsDigest(algo.name, f.name); ok && !f.dir {
				ds = append(ds, d)
			}
		}
	}
	return ds, nil
}

// opfsDigest answers the digest a file algo/name stands for, if it is one in
// the form the store writes.
func opfsDigest(algo, name string) (Digest, bool) {
	d, err := Digest(algo + ":" + name).Sanitize()
	if err != nil || string(d) != algo+":"+name {
		return "", false
	}
	return d, true
}

// Namespaces implements [Namespacer]: a namespace with at least one finished
// marker.
func (s *OpfsStores) Namespaces(ctx context.Context) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if err := ctx.Err(); err != nil {
			yield("", err)
			return
		}
		unlock, err := s.lockFor(ctx)
		if err != nil {
			yield("", err)
			return
		}
		segs := make([]string, 0, len(s.spaces))
		for seg := range s.spaces {
			segs = append(segs, seg)
		}
		unlock()
		for _, seg := range segs {
			id, err := namespaceID(seg)
			if err != nil || namespaceSegment(id) != seg {
				continue
			}
			unlock, err := s.lockFor(ctx)
			if err != nil {
				yield("", err)
				return
			}
			found, err := s.hasMarker(seg)
			unlock()
			if err != nil {
				yield("", err)
				return
			}
			if !found {
				continue
			}
			if !yield(id, nil) {
				return
			}
			if err := ctx.Err(); err != nil {
				yield("", err)
				return
			}
		}
	}
}

func (s *OpfsStores) hasMarker(seg string) (bool, error) {
	ds, err := s.markers(seg)
	if err != nil {
		return false, err
	}
	for _, d := range ds {
		if _, ok, err := s.readRef(seg, d); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// Reclaim implements [Reclaimer]. Erasing a blob's last reference removes its
// bytes at once, so what is left to take is what a worker terminated in the
// middle of an Add or an Erase left -- which opening sweeps as well: bytes no
// record names, unfinished records and markers, a marker whose blob has no
// record, a blob no store references. What an Add of this opener is writing
// is skipped, whatever grace is, since the opener knows which it is; grace
// must still be positive.
func (s *OpfsStores) Reclaim(ctx context.Context, grace time.Duration) (int, error) {
	if grace <= 0 {
		return 0, errNoGrace
	}
	unlock, err := s.lockFor(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return s.sweep(ctx)
}

// sweep removes, in this order: unfinished markers and markers whose blob has
// no record; records that are unfinished or that no marker references, and
// their bytes; data files no record names and no Add is writing. It answers
// how many data files it removed. Files whose names the layout does not use
// are left alone.
func (s *OpfsStores) sweep(ctx context.Context) (int, error) {
	pooled := map[Digest]bool{}
	hasBlob := func(d Digest) (bool, error) {
		if ok, seen := pooled[d]; seen {
			return ok, nil
		}
		_, ok, err := s.readBlob(d)
		pooled[d] = ok
		return ok, err
	}

	refs, err := s.dir(false, "refs")
	if err != nil {
		return 0, err
	}
	segs, err := opfsList(refs)
	if err != nil {
		return 0, err
	}
	referenced := map[Digest]bool{}
	for _, seg := range segs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !seg.dir {
			continue
		}
		if id, err := namespaceID(seg.name); err != nil || namespaceSegment(id) != seg.name {
			continue
		}
		s.spaces[seg.name] = struct{}{}
		ds, err := s.markers(seg.name)
		if err != nil {
			return 0, err
		}
		for _, d := range ds {
			_, ok, err := s.readRef(seg.name, d)
			if err != nil {
				return 0, err
			}
			if ok {
				if ok, err = hasBlob(d); err != nil {
					return 0, err
				}
			}
			if ok {
				referenced[d] = true
				continue
			}
			dir, err := s.refDir(seg.name, string(d.Algorithm()), false)
			if err != nil {
				return 0, err
			}
			if err := opfsRemove(dir, d.Encoded()); err != nil {
				return 0, err
			}
		}
	}

	n := 0
	keep := map[string]bool{}
	blobs, err := s.dir(false, "blob")
	if err != nil {
		return 0, err
	}
	algos, err := opfsList(blobs)
	if err != nil {
		return 0, err
	}
	for _, algo := range algos {
		if !algo.dir {
			continue
		}
		dir, err := s.dir(false, "blob", algo.name)
		if err != nil {
			return 0, err
		}
		files, err := opfsList(dir)
		if err != nil {
			return 0, err
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return n, err
			}
			d, ok := opfsDigest(algo.name, f.name)
			if !ok || f.dir {
				continue
			}
			if referenced[d] {
				b, ok, err := s.readBlob(d)
				if err != nil {
					return n, err
				}
				if ok {
					keep[b.Data] = true
					continue
				}
			}
			dropped, err := s.dropBlob(d)
			if err != nil {
				return n, err
			}
			if dropped {
				n++
			}
		}
	}

	data, err := s.dir(false, "data")
	if err != nil {
		return n, err
	}
	files, err := opfsList(data)
	if err != nil {
		return n, err
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if f.dir || !opfsDataName(f.name) || keep[f.name] {
			continue
		}
		if _, ok := s.writing[f.name]; ok {
			continue
		}
		if _, ok := s.data[f.name]; ok {
			continue
		}
		if err := opfsRemove(data, f.name); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// opfsData is a data file open for reading, shared by every reader of it: an
// access handle is exclusive, and its reads are positional.
type opfsData struct {
	h       js.Value
	readers int
	doomed  bool
}

func (s *OpfsStores) openData(name string) (*opfsData, error) {
	if d, ok := s.data[name]; ok {
		d.readers++
		return d, nil
	}
	dir, err := s.dir(false, "data")
	if err != nil {
		return nil, err
	}
	f, err := opfsAwaitCall(dir, "getFileHandle", name)
	if err != nil {
		return nil, err
	}
	h, err := opfsAwaitCall(f, "createSyncAccessHandle")
	if err != nil {
		return nil, err
	}
	d := &opfsData{h: h, readers: 1}
	s.data[name] = d
	return d, nil
}

func (s *OpfsStores) closeData(name string, d *opfsData) error {
	d.readers--
	if d.readers > 0 || s.data[name] != d {
		return nil
	}
	delete(s.data, name)
	_, err := opfsCall(d.h, "close")
	if d.doomed && !s.closed {
		if dir, derr := s.dir(false, "data"); derr == nil {
			err = errors.Join(err, opfsRemove(dir, name))
		}
	}
	return err
}

type opfsReader struct {
	g      *OpfsStores
	name   string
	data   *opfsData
	size   int64
	off    int64
	buf    js.Value
	closed bool
}

func (r *opfsReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, errOpfsClosed
	}
	if r.off >= r.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := int(min(int64(len(p)), opfsChunk, r.size-r.off))
	if r.buf.IsUndefined() || r.buf.Length() < n {
		r.buf = js.Global().Get("Uint8Array").New(int(min(int64(opfsChunk), r.size)))
	}
	view := r.buf.Call("subarray", 0, n)
	got, err := opfsCall(r.data.h, "read", view, map[string]any{"at": r.off})
	if err != nil {
		return 0, err
	}
	m := got.Int()
	if m == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	js.CopyBytesToGo(p[:m], view)
	r.off += int64(m)
	return m, nil
}

func (r *opfsReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.off
	case io.SeekEnd:
		offset += r.size
	default:
		return r.off, errors.New("opfs: invalid whence")
	}
	if offset < 0 {
		return r.off, errors.New("opfs: negative position")
	}
	r.off = offset
	return offset, nil
}

func (r *opfsReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	if r.g.closed {
		return nil
	}
	return r.g.closeData(r.name, r.data)
}

// opfsWriteData writes all of r to a new data file, chunk by chunk, flushes
// it, and answers its size.
func opfsWriteData(ctx context.Context, dir js.Value, name string, r io.Reader) (int64, error) {
	f, err := opfsAwaitCall(dir, "getFileHandle", name, opfsCreate)
	if err != nil {
		return 0, err
	}
	h, err := opfsAwaitCall(f, "createSyncAccessHandle")
	if err != nil {
		return 0, err
	}
	defer opfsCall(h, "close")

	buf := make([]byte, opfsChunk)
	u8 := js.Global().Get("Uint8Array").New(opfsChunk)
	at := js.ValueOf(map[string]any{"at": 0})
	var off int64
	for {
		if err := ctx.Err(); err != nil {
			return off, err
		}
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			js.CopyBytesToJS(u8, buf[:n])
			view := u8
			if n < opfsChunk {
				view = u8.Call("subarray", 0, n)
			}
			at.Set("at", off)
			wrote, err := opfsCall(h, "write", view, at)
			if err != nil {
				return off, err
			}
			if wrote.Int() != n {
				return off, fmt.Errorf("opfs: wrote %d of %d bytes", wrote.Int(), n)
			}
			off += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return off, fmt.Errorf("read: %w", rerr)
		}
	}
	if _, err := opfsCall(h, "flush"); err != nil {
		return off, err
	}
	return off, nil
}

// The JS side.

var opfsCreate = js.ValueOf(map[string]any{"create": true})

// opfsError is an exception of the File System API, by its DOMException name.
type opfsError struct {
	name, message string
}

func (e *opfsError) Error() string { return "opfs: " + e.name + ": " + e.message }

func (e *opfsError) Is(target error) bool {
	return target == ErrNotExist && e.name == "NotFoundError"
}

func opfsErrorName(err error) string {
	var e *opfsError
	if errors.As(err, &e) {
		return e.name
	}
	return ""
}

func opfsErr(v js.Value) error {
	if v.Type() == js.TypeObject {
		return &opfsError{name: v.Get("name").String(), message: v.Get("message").String()}
	}
	return &opfsError{name: "Error", message: v.String()}
}

// opfsCall calls a method, answering what it throws as an error.
func opfsCall(v js.Value, method string, args ...any) (r js.Value, err error) {
	defer func() {
		if p := recover(); p != nil {
			e, ok := p.(js.Error)
			if !ok {
				panic(p)
			}
			err = opfsErr(e.Value)
		}
	}()
	return v.Call(method, args...), nil
}

// opfsAwait blocks this goroutine until the promise settles. The JS event
// loop runs meanwhile: the goroutine waits on a channel the callbacks send to.
func opfsAwait(p js.Value) (js.Value, error) {
	type settled struct {
		v   js.Value
		err error
	}
	ch := make(chan settled, 1)
	resolve := js.FuncOf(func(_ js.Value, args []js.Value) any {
		ch <- settled{v: args[0]}
		return nil
	})
	defer resolve.Release()
	reject := js.FuncOf(func(_ js.Value, args []js.Value) any {
		ch <- settled{err: opfsErr(args[0])}
		return nil
	})
	defer reject.Release()
	p.Call("then", resolve, reject)
	r := <-ch
	return r.v, r.err
}

func opfsAwaitCall(v js.Value, method string, args ...any) (js.Value, error) {
	p, err := opfsCall(v, method, args...)
	if err != nil {
		return js.Value{}, err
	}
	return opfsAwait(p)
}

func opfsDir(parent js.Value, name string, create bool) (js.Value, error) {
	if create {
		return opfsAwaitCall(parent, "getDirectoryHandle", name, opfsCreate)
	}
	return opfsAwaitCall(parent, "getDirectoryHandle", name)
}

// opfsWithFile runs fn with an access handle on the file, and closes it.
func opfsWithFile(dir js.Value, name string, create bool, fn func(h js.Value) error) error {
	var f js.Value
	var err error
	if create {
		f, err = opfsAwaitCall(dir, "getFileHandle", name, opfsCreate)
	} else {
		f, err = opfsAwaitCall(dir, "getFileHandle", name)
	}
	if err != nil {
		return err
	}
	h, err := opfsAwaitCall(f, "createSyncAccessHandle")
	if err != nil {
		return err
	}
	err = fn(h)
	if _, cerr := opfsCall(h, "close"); err == nil {
		err = cerr
	}
	return err
}

func opfsReadHandle(h js.Value) ([]byte, error) {
	size, err := opfsCall(h, "getSize")
	if err != nil {
		return nil, err
	}
	n := size.Int()
	u8 := js.Global().Get("Uint8Array").New(n)
	got, err := opfsCall(h, "read", u8, map[string]any{"at": 0})
	if err != nil {
		return nil, err
	}
	b := make([]byte, got.Int())
	js.CopyBytesToGo(b, u8)
	return b, nil
}

// opfsWriteHandle writes p at off, cuts the file there, and flushes.
func opfsWriteHandle(h js.Value, off int64, p []byte) error {
	u8 := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(u8, p)
	wrote, err := opfsCall(h, "write", u8, map[string]any{"at": off})
	if err != nil {
		return err
	}
	if wrote.Int() != len(p) {
		return fmt.Errorf("opfs: wrote %d of %d bytes", wrote.Int(), len(p))
	}
	if _, err := opfsCall(h, "truncate", off+int64(len(p))); err != nil {
		return err
	}
	_, err = opfsCall(h, "flush")
	return err
}

func opfsReadFile(dir js.Value, name string) ([]byte, error) {
	var b []byte
	err := opfsWithFile(dir, name, false, func(h js.Value) (err error) {
		b, err = opfsReadHandle(h)
		return err
	})
	return b, err
}

// opfsWriteFile writes p as the whole content of the file.
func opfsWriteFile(dir js.Value, name string, p []byte) error {
	return opfsWithFile(dir, name, true, func(h js.Value) error {
		return opfsWriteHandle(h, 0, p)
	})
}

// opfsRemove removes the file name from dir. Nothing under the name, or a
// directory, is left as it is: the store removes files only.
func opfsRemove(dir js.Value, name string) error {
	if _, err := opfsAwaitCall(dir, "getFileHandle", name); opfsAbsent(err) {
		return nil
	} else if err != nil {
		return err
	}
	_, err := opfsAwaitCall(dir, "removeEntry", name)
	if errors.Is(err, ErrNotExist) {
		return nil
	}
	return err
}

type opfsEntry struct {
	name string
	dir  bool
}

func opfsList(dir js.Value) ([]opfsEntry, error) {
	it, err := opfsCall(dir, "entries")
	if err != nil {
		return nil, err
	}
	var es []opfsEntry
	for {
		next, err := opfsAwaitCall(it, "next")
		if err != nil {
			return nil, err
		}
		if next.Get("done").Bool() {
			return es, nil
		}
		v := next.Get("value")
		es = append(es, opfsEntry{name: v.Index(0).String(), dir: v.Index(1).Get("kind").String() == "directory"})
	}
}
