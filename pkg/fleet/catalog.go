package fleet

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
)

type catalog struct {
	specs    []InstanceSpec
	byType   map[string]InstanceSpec
	defaults map[string][]string
}

var (
	active atomic.Pointer[catalog]
	// writeMu serialises snapshot writers so concurrent refreshes cannot drop
	// each other's additions; readers stay lock-free through active.
	writeMu sync.Mutex
)

func init() {
	active.Store(newCatalog(seedCatalog))
}

func currentCatalog() *catalog {
	return active.Load()
}

// Catalog returns a copy of the instance types the fleet can currently launch.
func Catalog() []InstanceSpec {
	return slices.Clone(currentCatalog().specs)
}

func newCatalog(specs []InstanceSpec) *catalog {
	c := &catalog{
		specs:  slices.Clone(specs),
		byType: make(map[string]InstanceSpec, len(specs)),
	}
	for _, s := range c.specs {
		c.byType[s.Type] = s
	}
	c.defaults = defaultFamilies(c.specs)
	return c
}

func mergeCatalog(prev *catalog, discovered []InstanceSpec) (*catalog, []string) {
	seen := make(map[string]bool, len(discovered))
	var fresh []InstanceSpec
	for _, s := range discovered {
		if _, ok := prev.byType[s.Type]; ok || seen[s.Type] {
			continue
		}
		seen[s.Type] = true
		fresh = append(fresh, s)
	}
	if len(fresh) == 0 {
		return prev, nil
	}
	slices.SortFunc(fresh, func(a, b InstanceSpec) int {
		return cmp.Or(
			cmp.Compare(a.Family, b.Family),
			cmp.Compare(a.CPU, b.CPU),
			cmp.Compare(a.RAM, b.RAM),
			cmp.Compare(a.Type, b.Type),
		)
	})
	added := make([]string, len(fresh))
	for i, s := range fresh {
		added[i] = s.Type
	}
	specs := make([]InstanceSpec, 0, len(prev.specs)+len(fresh))
	specs = append(specs, prev.specs...)
	specs = append(specs, fresh...)
	return newCatalog(specs), added
}

// mergeIntoActive admits and merges under writeMu so the admission rules see
// the snapshot the merge will extend.
func mergeIntoActive(admit func(prev []InstanceSpec) []InstanceSpec) []string {
	writeMu.Lock()
	defer writeMu.Unlock()
	prev := active.Load()
	next, added := mergeCatalog(prev, admit(prev.specs))
	if len(added) > 0 {
		active.Store(next)
	}
	return added
}

// IsolateCatalogForTest restores the process-wide catalog and lookup state
// when the test ends, so a test that grows the catalog cannot leak into
// others. The calling test must not be parallel.
func IsolateCatalogForTest(t interface{ Cleanup(func()) }) {
	prev := active.Load()
	unresolvable.Clear()
	ensureFailedAt.Store(0)
	t.Cleanup(func() {
		active.Store(prev)
		unresolvable.Clear()
		ensureFailedAt.Store(0)
	})
}
