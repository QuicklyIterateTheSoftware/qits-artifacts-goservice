package apk

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"

	"golang.org/x/sync/singleflight"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// DefaultSegmentSize is the fixed segment size (10 MiB) used to split an APK
// for resumable per-segment downloads and SHA-256 verification.
const DefaultSegmentSize int64 = 10 << 20

const (
	segmentBufferSize = 64 << 10
	segmentCacheLimit = 16
)

// Segment describes one contiguous byte range of an APK and its SHA-256 digest.
type Segment struct {
	Index  int    `json:"index"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	SHA256 string `json:"sha256"`
}

// segmentCache lazily computes and caches per-segment SHA-256 lists keyed by
// an APK's immutable whole-file SHA-256. Concurrent readers for the same digest
// share a single streaming pass over the file.
type segmentCache struct {
	segmentSize int64
	limit       int
	compute     func(vol *blobfs.Store, row store.ApkFile, segmentSize int64) ([]Segment, error)

	mu      sync.Mutex
	entries map[string][]Segment
	order   []string

	flight singleflight.Group
}

func newSegmentCache(segmentSize int64, limit int) *segmentCache {
	return &segmentCache{
		segmentSize: segmentSize,
		limit:       limit,
		compute:     computeFileSegments,
		entries:     make(map[string][]Segment, max(0, limit)),
	}
}

func (c *segmentCache) get(vol *blobfs.Store, row store.ApkFile) ([]Segment, error) {
	if segs, ok := c.lookup(row.Sha256); ok {
		return segs, nil
	}
	v, err, _ := c.flight.Do(row.Sha256, func() (any, error) {
		if segs, ok := c.lookup(row.Sha256); ok {
			return segs, nil
		}
		segs, err := c.compute(vol, row, c.segmentSize)
		if err != nil {
			return nil, err
		}
		c.store(row.Sha256, segs)
		return segs, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]Segment), nil
}

func (c *segmentCache) lookup(digest string) ([]Segment, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	segs, ok := c.entries[digest]
	if !ok {
		return nil, false
	}
	c.touchLocked(digest)
	return segs, true
}

func (c *segmentCache) store(digest string, segs []Segment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[digest]; exists {
		c.entries[digest] = segs
		c.touchLocked(digest)
		return
	}
	if c.limit <= 0 {
		return
	}
	for len(c.order) >= c.limit {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
	c.entries[digest] = segs
	c.order = append(c.order, digest)
}

func (c *segmentCache) touchLocked(digest string) {
	for i, k := range c.order {
		if k == digest {
			copy(c.order[i:], c.order[i+1:])
			c.order[len(c.order)-1] = digest
			return
		}
	}
}

func computeFileSegments(vol *blobfs.Store, row store.ApkFile, segmentSize int64) ([]Segment, error) {
	f, _, err := vol.OpenFile(row.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return computeSegments(f, row.SizeBytes, segmentSize)
}

func computeSegments(r io.Reader, expectedSize, segmentSize int64) ([]Segment, error) {
	if segmentSize <= 0 {
		return nil, fmt.Errorf("segment size must be positive: %d", segmentSize)
	}
	if expectedSize <= 0 {
		return nil, fmt.Errorf("apk size must be positive: %d", expectedSize)
	}
	buf := make([]byte, segmentBufferSize)
	h := sha256.New()
	capacity := int((expectedSize + segmentSize - 1) / segmentSize)
	segments := make([]Segment, 0, capacity)

	var total int64
	for index := 0; ; index++ {
		h.Reset()
		var segLen int64
		eof := false
		for segLen < segmentSize {
			want := int64(len(buf))
			if rem := segmentSize - segLen; rem < want {
				want = rem
			}
			n, err := r.Read(buf[:want])
			if n > 0 {
				_, _ = h.Write(buf[:n])
				segLen += int64(n)
				total += int64(n)
				if total > expectedSize {
					return nil, fmt.Errorf("apk file size mismatch: read more than expected %d bytes", expectedSize)
				}
			}
			if err == io.EOF {
				eof = true
				break
			}
			if err != nil {
				return nil, err
			}
		}
		if segLen == 0 {
			break
		}
		segments = append(segments, Segment{
			Index:  index,
			Offset: total - segLen,
			Length: segLen,
			SHA256: hex.EncodeToString(h.Sum(nil)),
		})
		if eof {
			break
		}
	}
	if total != expectedSize {
		return nil, fmt.Errorf("apk file size mismatch: read %d bytes, expected %d", total, expectedSize)
	}
	return segments, nil
}
