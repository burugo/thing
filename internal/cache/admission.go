package cache

import (
	"fmt"
	"hash/fnv"
	"strings"
	"sync"

	"github.com/burugo/thing/internal/types"
)

const (
	rangeDirectLimit         = 16
	defaultDirectLimit       = 64
	maxActiveKeysPerTemplate = 256
	doorkeeperCapacity       = 512
	maxTrackedTemplates      = 4096
)

// GlobalQueryAdmission tracks per-template query cardinality to automatically
// skip caching one-shot high-cardinality cursor queries while preserving model
// cache reuse and keeping hot lists cached.
var GlobalQueryAdmission = NewQueryAdmissionController()

type doorkeeperRing struct {
	ring []uint64
	set  map[uint64]struct{}
	pos  int
	full bool
}

func newDoorkeeperRing() *doorkeeperRing {
	return &doorkeeperRing{
		ring: make([]uint64, doorkeeperCapacity),
		set:  make(map[uint64]struct{}, doorkeeperCapacity),
	}
}

func (d *doorkeeperRing) seenAndRecord(h uint64) bool {
	if _, ok := d.set[h]; ok {
		delete(d.set, h)
		return true
	}
	if d.full {
		old := d.ring[d.pos]
		delete(d.set, old)
	}
	d.ring[d.pos] = h
	d.set[h] = struct{}{}
	d.pos++
	if d.pos >= len(d.ring) {
		d.pos = 0
		d.full = true
	}
	return false
}

type templateStats struct {
	isRange          bool
	distinctAdmitted int
	activeRegistered int
	admittedHashes   map[uint64]struct{}
	doorkeeper       *doorkeeperRing
}

// QueryAdmissionController enforces automatic two-hit admission and per-template
// active key caps without evicting already-cached entries.
type QueryAdmissionController struct {
	mu        sync.Mutex
	templates map[string]*templateStats
	order     []string // FIFO insertion order for bounding tracked templates
}

// NewQueryAdmissionController creates a fresh QueryAdmissionController.
func NewQueryAdmissionController() *QueryAdmissionController {
	return &QueryAdmissionController{
		templates: make(map[string]*templateStats),
	}
}

// Reset clears all tracked template statistics.
func (c *QueryAdmissionController) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.templates = make(map[string]*templateStats)
	c.order = nil
}

func hashCacheKey(key string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return h.Sum64()
}

func (c *QueryAdmissionController) getOrCreateLocked(tmpl string, isRange bool) *templateStats {
	if st, ok := c.templates[tmpl]; ok {
		return st
	}
	if len(c.templates) >= maxTrackedTemplates && len(c.order) > 0 {
		// Prefer evicting the oldest inactive template so hot templates stay tracked.
		evictIdx := 0
		for i, k := range c.order {
			if existing, ok := c.templates[k]; ok && existing.activeRegistered == 0 {
				evictIdx = i
				break
			}
		}
		oldest := c.order[evictIdx]
		c.order = append(c.order[:evictIdx], c.order[evictIdx+1:]...)
		delete(c.templates, oldest)
	}
	st := &templateStats{
		isRange:        isRange,
		admittedHashes: make(map[uint64]struct{}, 64),
	}
	c.templates[tmpl] = st
	c.order = append(c.order, tmpl)
	return st
}

// ShouldAdmit reports whether a query cache key on cache miss should be written
// to the query cache and registered in GlobalCacheIndex.
func (c *QueryAdmissionController) ShouldAdmit(tableName, prefix, cacheKey string, params types.QueryParams) bool {
	if tableName == "" || cacheKey == "" {
		return false
	}
	tmpl, isRange := buildQueryTemplate(prefix, tableName, params)
	keyHash := hashCacheKey(cacheKey)

	c.mu.Lock()
	defer c.mu.Unlock()

	st := c.getOrCreateLocked(tmpl, isRange)
	if st.activeRegistered >= maxActiveKeysPerTemplate {
		return false
	}
	// Already admitted previously (e.g. re-fetched after invalidation or TTL expiry).
	if _, ok := st.admittedHashes[keyHash]; ok {
		return true
	}
	directLimit := defaultDirectLimit
	if st.isRange {
		directLimit = rangeDirectLimit
	}
	if st.distinctAdmitted < directLimit {
		st.distinctAdmitted++
		st.admittedHashes[keyHash] = struct{}{}
		return true
	}
	if st.doorkeeper == nil {
		st.doorkeeper = newDoorkeeperRing()
	}
	if st.doorkeeper.seenAndRecord(keyHash) {
		st.distinctAdmitted++
		// Keep admittedHashes bounded so a high-cardinality template cannot grow unbounded.
		if len(st.admittedHashes) < maxActiveKeysPerTemplate*2 {
			st.admittedHashes[keyHash] = struct{}{}
		}
		return true
	}
	return false
}

// OnRegister records that a key for the given template was added to CacheIndex.
func (c *QueryAdmissionController) OnRegister(tmpl string, isRange bool) {
	if tmpl == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.getOrCreateLocked(tmpl, isRange)
	st.activeRegistered++
}

// OnDeregister records that a key for the given template was removed from CacheIndex.
func (c *QueryAdmissionController) OnDeregister(tmpl string) {
	if tmpl == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.templates[tmpl]; ok && st.activeRegistered > 0 {
		st.activeRegistered--
	}
}

func extractKeyPrefix(cacheKey string) string {
	if idx := strings.IndexByte(cacheKey, ':'); idx > 0 {
		return cacheKey[:idx]
	}
	return "list"
}

// buildQueryTemplate normalizes a query into a cardinality template independent
// of argument values and inline numeric/string literals.
func buildQueryTemplate(prefix, tableName string, params types.QueryParams) (string, bool) {
	normWhere, isRange := normalizeWhereForTemplate(params.Where)
	return fmt.Sprintf("%s\x00%s\x00%t\x00%s\x00%s",
		prefix, tableName, params.IncludeDeleted, strings.TrimSpace(params.Order), normWhere), isRange
}

func normalizeWhereForTemplate(where string) (normalized string, isRange bool) {
	where = strings.TrimSpace(where)
	if where == "" {
		return "", false
	}
	var sb strings.Builder
	sb.Grow(len(where))

	for i := 0; i < len(where); {
		ch := where[i]

		// Normalize single-quoted string literals to ?.
		if ch == '\'' {
			sb.WriteByte('?')
			i++
			for i < len(where) {
				if where[i] == '\'' {
					if i+1 < len(where) && where[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}

		// Preserve quoted identifiers verbatim so digits inside identifiers stay intact.
		if ch == '"' || ch == '`' {
			quote := ch
			sb.WriteByte(ch)
			i++
			for i < len(where) {
				sb.WriteByte(where[i])
				if where[i] == quote {
					i++
					break
				}
				i++
			}
			continue
		}

		// Detect range operators (<, <=, >, >=).
		if ch == '<' || ch == '>' {
			isRange = true
			sb.WriteByte(ch)
			i++
			if i < len(where) && where[i] == '=' {
				sb.WriteByte('=')
				i++
			}
			continue
		}

		// Normalize standalone numeric literals to ?.
		if ch >= '0' && ch <= '9' {
			prevIsIdent := i > 0 && isIdentChar(where[i-1])
			if !prevIsIdent {
				sb.WriteByte('?')
				i++
				for i < len(where) && ((where[i] >= '0' && where[i] <= '9') || where[i] == '.') {
					i++
				}
				continue
			}
		}

		sb.WriteByte(ch)
		i++
	}
	return sb.String(), isRange
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
