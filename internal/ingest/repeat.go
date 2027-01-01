package ingest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// takenBatches remembers the batches taken lately, by sensor and content.
//
// A sensor that gets no answer in time sends the same bytes again, and the
// first copy may well be stored: a slow database holds the answer back, not
// the insert. Without this every such batch was stored once per attempt. The
// zero value is ready to use.
//
// Across a restart: a clean stop saves the memory after the last insert, and
// the next start loads it, so a batch that was stored before the stop and is
// sent again after it is still a repeat. A crash saves nothing. A batch taken
// since the last clean stop and sent again after a crash is stored again, on
// purpose: up to 100 of its events may have been in memory only, and a copy too
// many is better than an event too few.
type takenBatches struct {
	mu    sync.Mutex
	byKey map[batchKey]*takenBatch
	order []batchKey // a ring: the oldest key makes room for the newest
	next  int
	max   int // 0 means defaultTakenBatches
}

type batchKey [sha256.Size]byte

type takenBatch struct {
	done chan struct{} // closed once the first copy is dealt with
	ok   bool          // whether it was taken; read after done
}

// defaultTakenBatches is what is remembered: a few MB, and hours of traffic at
// one batch a second.
const defaultTakenBatches = 20000

func keyOf(sensorID string, body []byte) batchKey {
	h := sha256.New()
	h.Write([]byte(sensorID))
	h.Write([]byte{0})
	h.Write(body)
	var k batchKey
	h.Sum(k[:0])
	return k
}

// claim gives the first copy of a batch an entry: the caller processes the
// batch and then calls finish. A later copy waits until the first is dealt
// with and gets nil when that one was taken; when it failed, the claim passes
// on. The error is ctx's, when it ends the wait.
func (t *takenBatches) claim(ctx context.Context, k batchKey) (*takenBatch, error) {
	for {
		t.mu.Lock()
		b, seen := t.byKey[k]
		if !seen {
			b = t.addLocked(k)
			t.mu.Unlock()
			return b, nil
		}
		t.mu.Unlock()
		select {
		case <-b.done:
			if b.ok {
				return nil, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (t *takenBatches) addLocked(k batchKey) *takenBatch {
	limit := t.max
	if limit <= 0 {
		limit = defaultTakenBatches
	}
	if t.byKey == nil {
		t.byKey = make(map[batchKey]*takenBatch)
	}
	if len(t.order) < limit {
		t.order = append(t.order, k)
	} else {
		delete(t.byKey, t.order[t.next])
		t.order[t.next] = k
		t.next = (t.next + 1) % limit
	}
	b := &takenBatch{done: make(chan struct{})}
	t.byKey[k] = b
	return b
}

// finish records what became of a claimed batch and lets the copies that wait
// for it go on. A batch that was not taken is forgotten, so the next copy is
// processed.
func (t *takenBatches) finish(k batchKey, b *takenBatch, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !ok && t.byKey[k] == b {
		delete(t.byKey, k)
	}
	b.ok = ok
	close(b.done)
}

// save writes the batches taken so far to path, oldest first. Call it after the
// last insert: what is in the file counts as stored.
func (t *takenBatches) save(path string) error {
	t.mu.Lock()
	keys := make([]byte, 0, len(t.order)*len(batchKey{}))
	for i := range t.order {
		k := t.order[(t.next+i)%len(t.order)]
		b := t.byKey[k]
		if b == nil {
			continue
		}
		select {
		case <-b.done:
			keys = append(keys, k[:]...)
		default: // still in progress: not stored, as far as anyone knows
		}
	}
	t.mu.Unlock()

	// A temporary file and a rename, so a crash leaves the old file or the new.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".taken-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(keys); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// load remembers the batches save wrote to path. No file is an empty memory.
func (t *takenBatches) load(path string) (n int, err error) {
	keys, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	const size = len(batchKey{})
	if len(keys)%size != 0 {
		return 0, fmt.Errorf("%s holds %d bytes, not a list of %d-byte keys", path, len(keys), size)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for ; len(keys) > 0; keys = keys[size:] {
		k := batchKey(keys[:size])
		if _, seen := t.byKey[k]; seen {
			continue
		}
		b := t.addLocked(k)
		b.ok = true
		close(b.done)
		n++
	}
	return n, nil
}

// LoadTaken reads the batches an earlier run took, so one that is sent again
// now is a repeat. It returns how many it read.
func (h *Handler) LoadTaken(path string) (int, error) { return h.taken.load(path) }

// SaveTaken writes the batches taken so far for the next run. Call it once no
// request is served any more and the output has written its buffer.
func (h *Handler) SaveTaken(path string) error { return h.taken.save(path) }
