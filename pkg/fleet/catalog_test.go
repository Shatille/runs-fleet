package fleet

import (
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func swapCatalogForTest(t *testing.T, c *catalog) {
	t.Helper()
	IsolateCatalogForTest(t)
	active.Store(c)
}

func typeInfo(name string, archs []types.ArchitectureType, vcpu int32, mib int64) types.InstanceTypeInfo {
	return types.InstanceTypeInfo{
		InstanceType:      types.InstanceType(name),
		CurrentGeneration: aws.Bool(true),
		BareMetal:         aws.Bool(false),
		ProcessorInfo:     &types.ProcessorInfo{SupportedArchitectures: archs},
		VCpuInfo:          &types.VCpuInfo{DefaultVCpus: aws.Int32(vcpu)},
		MemoryInfo:        &types.MemoryInfo{SizeInMiB: aws.Int64(mib)},
	}
}

func armInfo(name string, vcpu int32, gib int64) types.InstanceTypeInfo {
	return typeInfo(name, []types.ArchitectureType{types.ArchitectureTypeArm64}, vcpu, gib*1024)
}

func x86Info(name string, vcpu int32, gib int64) types.InstanceTypeInfo {
	return typeInfo(name, []types.ArchitectureType{types.ArchitectureTypeX8664}, vcpu, gib*1024)
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

func TestSeedDefaultsMatchHandWrittenSets(t *testing.T) {
	c := newCatalog(seedCatalog)

	wantAMD := []string{"c6i", "c7i", "c8a", "c8i", "m6i", "m7i", "m8a", "m8i"}
	wantARM := []string{"c7g", "c8g", "c9g", "m7g", "m8g", "m9g", "r8g"}

	if got := c.defaults[archAMD64]; !slices.Equal(got, wantAMD) {
		t.Errorf("amd64 defaults = %v, want %v", got, wantAMD)
	}
	if got := c.defaults[archARM64]; !slices.Equal(got, wantARM) {
		t.Errorf("arm64 defaults = %v, want %v", got, wantARM)
	}
	if got, want := c.defaults[""], append(slices.Clone(wantARM), wantAMD...); !slices.Equal(got, want) {
		t.Errorf("no-arch defaults = %v, want %v", got, want)
	}
}

func TestDefaultsFromTokyoShapedSnapshot(t *testing.T) {
	specs := slices.Clone(seedCatalog)
	specs = append(specs,
		InstanceSpec{Type: "c6a.xlarge", CPU: 4, RAM: 8, Arch: archAMD64, Family: "c6a", Gen: 6},
		InstanceSpec{Type: "c7a.xlarge", CPU: 4, RAM: 8, Arch: archAMD64, Family: "c7a", Gen: 7},
		InstanceSpec{Type: "m6a.xlarge", CPU: 4, RAM: 16, Arch: archAMD64, Family: "m6a", Gen: 6},
		InstanceSpec{Type: "m7a.xlarge", CPU: 4, RAM: 16, Arch: archAMD64, Family: "m7a", Gen: 7},
		InstanceSpec{Type: "r7a.xlarge", CPU: 4, RAM: 32, Arch: archAMD64, Family: "r7a", Gen: 7},
		InstanceSpec{Type: "c8gd.xlarge", CPU: 4, RAM: 8, Arch: archARM64, Family: "c8gd", Gen: 8},
		InstanceSpec{Type: "c7ad.xlarge", CPU: 4, RAM: 8, Arch: archAMD64, Family: "c7ad", Gen: 7},
		InstanceSpec{Type: "t9g.medium", CPU: 2, RAM: 4, Arch: archARM64, Family: "t9g", Gen: 9},
	)
	c := newCatalog(specs)

	wantAMD := []string{"c6a", "c6i", "c7a", "c7i", "c8a", "c8i", "m6a", "m6i", "m7a", "m7i", "m8a", "m8i"}
	wantARM := []string{"c7g", "c8g", "c9g", "m7g", "m8g", "m9g", "r8g"}
	if got := c.defaults[archAMD64]; !slices.Equal(got, wantAMD) {
		t.Errorf("amd64 defaults = %v, want %v", got, wantAMD)
	}
	if got := c.defaults[archARM64]; !slices.Equal(got, wantARM) {
		t.Errorf("arm64 defaults = %v, want %v", got, wantARM)
	}
}

func TestDefaultsFollowNewestGenerationPerClass(t *testing.T) {
	specs := slices.Clone(seedCatalog)
	specs = append(specs, InstanceSpec{Type: "c10g.xlarge", CPU: 4, RAM: 8, Arch: archARM64, Family: "c10g", Gen: 10})
	swapCatalogForTest(t, newCatalog(specs))

	want := []string{"c10g", "c8g", "c9g", "m7g", "m8g", "m9g", "r8g"}
	if got := DefaultFlexibleFamilies(archARM64); !slices.Equal(got, want) {
		t.Errorf("arm64 defaults = %v, want %v (a new c generation must not move the m or r floor)", got, want)
	}
	got := ResolveInstanceTypes(FlexibleSpec{CPUMin: 4, CPUMax: 4, RAMMin: 32, RAMMax: 32, Arch: archARM64, Families: DefaultFlexibleFamilies(archARM64)})
	if len(got) == 0 || got[0] != "r8g.xlarge" {
		t.Errorf("4 vCPU / 32 GiB arm64 resolved to %v, want r8g.xlarge first", got)
	}
}

func TestDefaultsFollowNewestGravitonMemoryGeneration(t *testing.T) {
	specs := slices.Clone(seedCatalog)
	specs = append(specs, InstanceSpec{Type: "r9g.xlarge", CPU: 4, RAM: 32, Arch: archARM64, Family: "r9g", Gen: 9})
	c := newCatalog(specs)

	want := []string{"c7g", "c8g", "c9g", "m7g", "m8g", "m9g", "r9g"}
	if got := c.defaults[archARM64]; !slices.Equal(got, want) {
		t.Errorf("arm64 defaults = %v, want %v", got, want)
	}
}

func TestDefaultsIgnoreBurstableAndLocalDiskGenerations(t *testing.T) {
	specs := slices.Clone(seedCatalog)
	specs = append(specs,
		InstanceSpec{Type: "t11g.xlarge", CPU: 4, RAM: 16, Arch: archARM64, Family: "t11g", Gen: 11},
		InstanceSpec{Type: "c11gd.xlarge", CPU: 4, RAM: 8, Arch: archARM64, Family: "c11gd", Gen: 11},
	)
	c := newCatalog(specs)

	want := []string{"c7g", "c8g", "c9g", "m7g", "m8g", "m9g", "r8g"}
	if got := c.defaults[archARM64]; !slices.Equal(got, want) {
		t.Errorf("arm64 defaults = %v, want %v", got, want)
	}
}

func TestMergeCatalogIsMonotonicAndOrdered(t *testing.T) {
	prev := newCatalog(seedCatalog)
	prevLen := len(prev.specs)

	discovered := []InstanceSpec{
		{Type: "t9g.medium", CPU: 2, RAM: 4, Arch: archARM64, Family: "t9g", Gen: 9},
		{Type: "c7a.xlarge", CPU: 4, RAM: 8, Arch: archAMD64, Family: "c7a", Gen: 7},
		{Type: "c7a.large", CPU: 2, RAM: 4, Arch: archAMD64, Family: "c7a", Gen: 7},
		{Type: "c7g.xlarge", CPU: 99, RAM: 99, Arch: archARM64, Family: "c7g", Gen: 7},
	}
	next, added := mergeCatalog(prev, discovered)

	wantAdded := []string{"c7a.large", "c7a.xlarge", "t9g.medium"}
	if !slices.Equal(added, wantAdded) {
		t.Errorf("added = %v, want %v", added, wantAdded)
	}
	if len(next.specs) != prevLen+3 {
		t.Fatalf("len(next.specs) = %d, want %d", len(next.specs), prevLen+3)
	}
	if !slices.Equal(next.specs[:prevLen], prev.specs) {
		t.Error("existing rows must keep their order and content")
	}
	var tail []string
	for _, s := range next.specs[prevLen:] {
		tail = append(tail, s.Type)
	}
	if !slices.Equal(tail, wantAdded) {
		t.Errorf("new rows = %v, want %v", tail, wantAdded)
	}
	if got := next.byType["c7g.xlarge"]; got.CPU != 4 {
		t.Errorf("existing c7g.xlarge row replaced: CPU = %d", got.CPU)
	}
	if len(prev.specs) != prevLen {
		t.Error("merge mutated the previous snapshot")
	}
	if _, ok := prev.byType["t9g.medium"]; ok {
		t.Error("merge mutated the previous snapshot's index")
	}

	again, addedAgain := mergeCatalog(next, nil)
	if len(addedAgain) != 0 || len(again.specs) != len(next.specs) {
		t.Errorf("an empty discovery must keep every type: added %v, len %d", addedAgain, len(again.specs))
	}
}

func TestCatalogReturnsCopy(t *testing.T) {
	got := Catalog()
	if len(got) == 0 {
		t.Fatal("Catalog() is empty")
	}
	got[0].Type = "mutated"
	if Catalog()[0].Type == "mutated" {
		t.Error("Catalog() exposes the live snapshot")
	}
}

func TestDefaultFlexibleFamiliesReadsSnapshot(t *testing.T) {
	specs := slices.Clone(seedCatalog)
	specs = append(specs, InstanceSpec{Type: "c7a.xlarge", CPU: 4, RAM: 8, Arch: archAMD64, Family: "c7a", Gen: 7})
	swapCatalogForTest(t, newCatalog(specs))

	if !slices.Contains(DefaultFlexibleFamilies(archAMD64), "c7a") {
		t.Errorf("DefaultFlexibleFamilies(amd64) = %v, want c7a included", DefaultFlexibleFamilies(archAMD64))
	}
	if spec, ok := GetInstanceSpec("c7a.xlarge"); !ok || spec.CPU != 4 {
		t.Errorf("GetInstanceSpec(c7a.xlarge) = %v, %v", spec, ok)
	}
	if got := GetInstanceArch("c7a.xlarge"); got != archAMD64 {
		t.Errorf("GetInstanceArch(c7a.xlarge) = %q", got)
	}
	if got := sortedCopy(DefaultFlexibleFamilies("")); len(got) != len(DefaultFlexibleFamilies(archARM64))+len(DefaultFlexibleFamilies(archAMD64)) {
		t.Errorf("no-arch defaults = %v", got)
	}
}
