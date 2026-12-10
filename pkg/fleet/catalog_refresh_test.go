package fleet

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type fakeInstanceTypes struct {
	pages [][]types.InstanceTypeInfo
	err   error
	known map[string]types.InstanceTypeInfo
	calls atomic.Int32
	mu    sync.Mutex
	input []*ec2.DescribeInstanceTypesInput
}

func (f *fakeInstanceTypes) DescribeInstanceTypes(_ context.Context, in *ec2.DescribeInstanceTypesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.input = append(f.input, in)
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if len(in.InstanceTypes) > 0 {
		var out []types.InstanceTypeInfo
		for _, it := range in.InstanceTypes {
			info, ok := f.known[string(it)]
			if !ok {
				return nil, &mockAPIError{code: "InvalidInstanceType", message: "The following supplied instance types do not exist: [" + string(it) + "]"}
			}
			out = append(out, info)
		}
		return &ec2.DescribeInstanceTypesOutput{InstanceTypes: out}, nil
	}
	page := 0
	if in.NextToken != nil {
		page = int(aws.ToString(in.NextToken)[0] - '0')
	}
	out := &ec2.DescribeInstanceTypesOutput{InstanceTypes: f.pages[page]}
	if page+1 < len(f.pages) {
		out.NextToken = aws.String(string(rune('0' + page + 1)))
	}
	return out, nil
}

func TestRefreshCatalogPaginatesFiltersAndMerges(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	before := len(Catalog())

	client := &fakeInstanceTypes{pages: [][]types.InstanceTypeInfo{
		{armInfo("t9g.medium", 2, 4), x86Info("t2.medium", 2, 4)},
		{x86Info("c7a.xlarge", 4, 8), armInfo("c7g.xlarge", 4, 8)},
	}}
	added, err := RefreshCatalog(context.Background(), client)
	if err != nil {
		t.Fatalf("RefreshCatalog() error = %v", err)
	}
	if want := []string{"c7a.xlarge", "t9g.medium"}; !slices.Equal(added, want) {
		t.Errorf("added = %v, want %v", added, want)
	}
	if got := client.calls.Load(); got != 2 {
		t.Errorf("DescribeInstanceTypes calls = %d, want 2 pages", got)
	}
	filters := map[string][]string{}
	for _, f := range client.input[0].Filters {
		filters[aws.ToString(f.Name)] = f.Values
	}
	if !slices.Equal(filters["current-generation"], []string{"true"}) || !slices.Equal(filters["bare-metal"], []string{"false"}) {
		t.Errorf("filters = %v, want current-generation=true and bare-metal=false", filters)
	}
	if got := len(Catalog()); got != before+2 {
		t.Errorf("catalog size = %d, want %d", got, before+2)
	}
	if _, ok := GetInstanceSpec("t9g.medium"); !ok {
		t.Error("t9g.medium not resolvable after refresh")
	}

	second := &fakeInstanceTypes{pages: [][]types.InstanceTypeInfo{{armInfo("r9g.xlarge", 4, 32)}}}
	if _, err := RefreshCatalog(context.Background(), second); err != nil {
		t.Fatalf("second RefreshCatalog() error = %v", err)
	}
	for _, typ := range []string{"t9g.medium", "c7a.xlarge", "r9g.xlarge"} {
		if _, ok := GetInstanceSpec(typ); !ok {
			t.Errorf("%s missing after a refresh that did not list it", typ)
		}
	}
}

func TestRefreshCatalogErrorLeavesSnapshot(t *testing.T) {
	snap := newCatalog(seedCatalog)
	swapCatalogForTest(t, snap)

	_, err := RefreshCatalog(context.Background(), &fakeInstanceTypes{err: errors.New("throttled")})
	if err == nil {
		t.Fatal("RefreshCatalog() error = nil, want error")
	}
	if active.Load() != snap {
		t.Error("a failed refresh replaced the snapshot")
	}
}

func tokyoShapedDiscovery() *fakeInstanceTypes {
	return &fakeInstanceTypes{pages: [][]types.InstanceTypeInfo{{
		x86Info("c6a.large", 2, 4),
		x86Info("c7a.large", 2, 4),
		x86Info("c7a.xlarge", 4, 8),
		x86Info("m6a.large", 2, 8),
		x86Info("m7a.xlarge", 4, 16),
		x86Info("m8a.medium", 1, 4),
		x86Info("c8a.medium", 1, 2),
		armInfo("c8gd.xlarge", 4, 8),
		armInfo("t9g.medium", 2, 4),
	}}}
}

func TestRefreshCatalogKeepsPinnedFirstType(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	type key struct {
		arch   string
		cpuMin int
	}
	specFor := func(k key) FlexibleSpec {
		return FlexibleSpec{CPUMin: k.cpuMin, CPUMax: 2 * k.cpuMin, Arch: k.arch, Families: DefaultFlexibleFamilies(k.arch)}
	}
	var keys []key
	for _, arch := range []string{"", archAMD64, archARM64} {
		for _, cpu := range []int{2, 4, 8} {
			keys = append(keys, key{arch, cpu})
		}
	}
	before := map[key]string{}
	for _, k := range keys {
		got := ResolveInstanceTypes(specFor(k))
		if len(got) == 0 {
			t.Fatalf("seed resolved nothing for %+v", k)
		}
		before[k] = got[0]
	}

	if _, err := RefreshCatalog(context.Background(), tokyoShapedDiscovery()); err != nil {
		t.Fatalf("RefreshCatalog() error = %v", err)
	}
	if _, ok := GetInstanceSpec("c8a.medium"); ok {
		t.Error("c8a.medium (2 GiB) admitted")
	}
	for _, fam := range []string{"c6a", "c7a", "m6a", "m7a"} {
		if !slices.Contains(DefaultFlexibleFamilies(archAMD64), fam) {
			t.Fatalf("%s not a default after discovery: %v", fam, DefaultFlexibleFamilies(archAMD64))
		}
	}
	for _, k := range keys {
		if got := ResolveInstanceTypes(specFor(k)); len(got) == 0 || got[0] != before[k] {
			t.Errorf("arch=%q cpu=%d: first type after refresh = %v, want %q", k.arch, k.cpuMin, got, before[k])
		}
	}
}

func TestRefreshCatalogSingleVCPUFirstType(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	if _, err := RefreshCatalog(context.Background(), tokyoShapedDiscovery()); err != nil {
		t.Fatalf("RefreshCatalog() error = %v", err)
	}
	for arch, want := range map[string]string{archAMD64: "m8a.medium", "": "c7g.medium"} {
		got := ResolveInstanceTypes(FlexibleSpec{CPUMin: 1, CPUMax: 2, Arch: arch, Families: DefaultFlexibleFamilies(arch)})
		if len(got) == 0 || got[0] != want {
			t.Errorf("arch=%q cpu=1: first type = %v, want %q", arch, got, want)
		}
	}
}

func TestConcurrentRefreshesKeepEachOthersAdditions(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))

	clients := []*fakeInstanceTypes{
		{pages: [][]types.InstanceTypeInfo{{x86Info("c7a.xlarge", 4, 8)}}},
		{pages: [][]types.InstanceTypeInfo{{armInfo("t9g.medium", 2, 4)}}},
		{pages: [][]types.InstanceTypeInfo{{armInfo("r9g.xlarge", 4, 32)}}},
		{pages: [][]types.InstanceTypeInfo{{x86Info("m7a.xlarge", 4, 16)}}},
	}
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Go(func() {
			if _, err := RefreshCatalog(context.Background(), c); err != nil {
				t.Errorf("RefreshCatalog() error = %v", err)
			}
		})
	}
	wg.Wait()
	for _, typ := range []string{"c7a.xlarge", "t9g.medium", "r9g.xlarge", "m7a.xlarge"} {
		if _, ok := GetInstanceSpec(typ); !ok {
			t.Errorf("%s lost to a concurrent refresh", typ)
		}
	}
}

func TestResolveDuringRefreshIsRaceFree(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			spec := FlexibleSpec{CPUMin: 2, CPUMax: 8, Families: DefaultFlexibleFamilies("")}
			for ctx.Err() == nil {
				if len(ResolveInstanceTypes(spec)) == 0 {
					t.Error("ResolveInstanceTypes returned nothing mid-refresh")
					return
				}
				_ = GroupInstanceTypesByArch([]string{"c7a.xlarge", "c7g.xlarge"})
			}
		})
	}
	for i := range 20 {
		client := &fakeInstanceTypes{pages: [][]types.InstanceTypeInfo{{x86Info("c7a."+string(rune('a'+i))+"large", 2, 4)}}}
		if _, err := RefreshCatalog(context.Background(), client); err != nil {
			t.Fatalf("RefreshCatalog() error = %v", err)
		}
	}
	cancel()
	wg.Wait()
}

func TestEnsureInstanceTypesMergesUnknownType(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	client := &fakeInstanceTypes{known: map[string]types.InstanceTypeInfo{
		"c4.large": x86Info("c4.large", 2, 4),
	}}

	if err := EnsureInstanceTypes(context.Background(), client, []string{"c7g.xlarge", "c4.large", "c4.large"}); err != nil {
		t.Fatalf("EnsureInstanceTypes() error = %v", err)
	}
	if got := client.calls.Load(); got != 1 {
		t.Errorf("DescribeInstanceTypes calls = %d, want 1", got)
	}
	if got := client.input[0].InstanceTypes; !slices.Equal(got, []types.InstanceType{"c4.large"}) {
		t.Errorf("described %v, want only the unknown type", got)
	}
	if spec, ok := GetInstanceSpec("c4.large"); !ok || spec.Arch != archAMD64 {
		t.Errorf("c4.large not merged without a gen floor: %v %v", spec, ok)
	}
}

func TestEnsureInstanceTypesKnownTypesMakeNoCall(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	client := &fakeInstanceTypes{}

	if err := EnsureInstanceTypes(context.Background(), client, []string{"c7g.xlarge", "m8a.large", ""}); err != nil {
		t.Fatalf("EnsureInstanceTypes() error = %v", err)
	}
	if got := client.calls.Load(); got != 0 {
		t.Errorf("DescribeInstanceTypes calls = %d, want 0", got)
	}
}

func TestEnsureInstanceTypesToleratesUnknownToAWS(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	client := &fakeInstanceTypes{known: map[string]types.InstanceTypeInfo{
		"t9g.medium": armInfo("t9g.medium", 2, 4),
	}}

	if err := EnsureInstanceTypes(context.Background(), client, []string{"zz9.bogus", "t9g.medium"}); err != nil {
		t.Fatalf("EnsureInstanceTypes() error = %v", err)
	}
	if _, ok := GetInstanceSpec("t9g.medium"); !ok {
		t.Error("a bogus sibling type blocked t9g.medium from merging")
	}
	if _, ok := GetInstanceSpec("zz9.bogus"); ok {
		t.Error("bogus type admitted")
	}
}

func TestEnsureInstanceTypesRemembersUnresolvableTypes(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	client := &fakeInstanceTypes{known: map[string]types.InstanceTypeInfo{
		"c8gn.xlarge": armInfo("c8gn.xlarge", 4, 8),
	}}
	pinned := []string{"zz9.bogus", "c8gn.xlarge"}

	if err := EnsureInstanceTypes(context.Background(), client, pinned); err != nil {
		t.Fatalf("EnsureInstanceTypes() error = %v", err)
	}
	first := client.calls.Load()
	if first == 0 {
		t.Fatal("first lookup made no API call")
	}
	if err := EnsureInstanceTypes(context.Background(), client, pinned); err != nil {
		t.Fatalf("EnsureInstanceTypes() second error = %v", err)
	}
	if got := client.calls.Load(); got != first {
		t.Errorf("repeat lookup of unresolvable types made %d more API calls, want 0", got-first)
	}

	client.pages = [][]types.InstanceTypeInfo{{}}
	if _, err := RefreshCatalog(context.Background(), client); err != nil {
		t.Fatalf("RefreshCatalog() error = %v", err)
	}
	afterRefresh := client.calls.Load()
	if err := EnsureInstanceTypes(context.Background(), client, pinned); err != nil {
		t.Fatalf("EnsureInstanceTypes() third error = %v", err)
	}
	if client.calls.Load() == afterRefresh {
		t.Error("a catalog refresh did not give unresolvable types another lookup")
	}
}

func TestEnsureInstanceTypesReturnsOtherErrors(t *testing.T) {
	snap := newCatalog(seedCatalog)
	swapCatalogForTest(t, snap)

	err := EnsureInstanceTypes(context.Background(), &fakeInstanceTypes{err: errors.New("throttled")}, []string{"t9g.medium"})
	if err == nil {
		t.Fatal("EnsureInstanceTypes() error = nil, want error")
	}
	if active.Load() != snap {
		t.Error("a failed lookup replaced the snapshot")
	}
}

func TestEnsureInstanceTypesAppliesRAMFloor(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))
	client := &fakeInstanceTypes{known: map[string]types.InstanceTypeInfo{
		"c8a.medium": x86Info("c8a.medium", 1, 2),
	}}

	if err := EnsureInstanceTypes(context.Background(), client, []string{"c8a.medium"}); err != nil {
		t.Fatalf("EnsureInstanceTypes() error = %v", err)
	}
	if _, ok := GetInstanceSpec("c8a.medium"); ok {
		t.Error("a 2 GiB type was admitted through EnsureInstanceTypes")
	}
}

func TestEnsureInstanceTypesBacksOffAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		swapCatalogForTest(t, newCatalog(seedCatalog))
		client := &fakeInstanceTypes{err: errors.New("throttled")}

		if err := EnsureInstanceTypes(context.Background(), client, []string{"t9g.medium"}); err == nil {
			t.Fatal("EnsureInstanceTypes() error = nil, want error")
		}
		if got := client.calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}

		time.Sleep(ensureFailureBackoff - time.Second)
		if err := EnsureInstanceTypes(context.Background(), client, []string{"t9g.medium"}); err != nil {
			t.Errorf("EnsureInstanceTypes() inside backoff error = %v, want nil", err)
		}
		if got := client.calls.Load(); got != 1 {
			t.Errorf("calls inside backoff = %d, want 1", got)
		}

		time.Sleep(time.Second)
		client.err = nil
		client.known = map[string]types.InstanceTypeInfo{"t9g.medium": armInfo("t9g.medium", 2, 4)}
		if err := EnsureInstanceTypes(context.Background(), client, []string{"t9g.medium"}); err != nil {
			t.Fatalf("EnsureInstanceTypes() after backoff error = %v", err)
		}
		if got := client.calls.Load(); got != 2 {
			t.Errorf("calls after backoff = %d, want 2", got)
		}
		if _, ok := GetInstanceSpec("t9g.medium"); !ok {
			t.Error("t9g.medium not merged after backoff")
		}
	})
}

func TestEnsureInstanceTypesBackoffClearedByRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		swapCatalogForTest(t, newCatalog(seedCatalog))
		failing := &fakeInstanceTypes{err: errors.New("throttled")}
		if err := EnsureInstanceTypes(context.Background(), failing, []string{"t9g.medium"}); err == nil {
			t.Fatal("EnsureInstanceTypes() error = nil, want error")
		}

		healthy := &fakeInstanceTypes{
			pages: [][]types.InstanceTypeInfo{{}},
			known: map[string]types.InstanceTypeInfo{"t9g.medium": armInfo("t9g.medium", 2, 4)},
		}
		if _, err := RefreshCatalog(context.Background(), healthy); err != nil {
			t.Fatalf("RefreshCatalog() error = %v", err)
		}
		if err := EnsureInstanceTypes(context.Background(), healthy, []string{"t9g.medium"}); err != nil {
			t.Fatalf("EnsureInstanceTypes() error = %v", err)
		}
		if _, ok := GetInstanceSpec("t9g.medium"); !ok {
			t.Error("a successful refresh did not clear the lookup backoff")
		}
	})
}
