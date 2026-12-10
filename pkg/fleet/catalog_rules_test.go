package fleet

import (
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestAdmitDiscovered(t *testing.T) {
	metal := x86Info("c8i.metal-48xl", 192, 384)
	metal.BareMetal = aws.Bool(true)
	i386Only := typeInfo("c7i.large", []types.ArchitectureType{types.ArchitectureTypeI386}, 2, 4096)
	dual := typeInfo("c7a.large", []types.ArchitectureType{types.ArchitectureTypeI386, types.ArchitectureTypeX8664}, 2, 4096)

	infos := []types.InstanceTypeInfo{
		armInfo("t9g.medium", 2, 4),
		armInfo("t9g.micro", 2, 1),
		x86Info("c7a.xlarge", 4, 8),
		armInfo("c8gd.xlarge", 4, 8),
		x86Info("c8a.medium", 1, 2),
		x86Info("m8a.medium", 1, 4),
		armInfo("r9g.xlarge", 4, 32),
		dual,
		x86Info("t2.medium", 2, 4),
		x86Info("c4.large", 2, 4),
		x86Info("c5a.large", 2, 4),
		x86Info("t3a.medium", 2, 4),
		armInfo("c8gn.xlarge", 4, 8),
		x86Info("m8azn.xlarge", 4, 16),
		x86Info("c7i-flex.large", 2, 4),
		armInfo("x8g.xlarge", 4, 64),
		armInfo("c7g.metal", 64, 128),
		metal,
		x86Info("c8i.96xlarge", 384, 768),
		i386Only,
	}

	got := admitDiscovered(seedCatalog, infos)
	var names []string
	for _, s := range got {
		names = append(names, s.Type)
	}
	want := []string{"t9g.medium", "c7a.xlarge", "c8gd.xlarge", "m8a.medium", "r9g.xlarge", "c7a.large"}
	if !slices.Equal(names, want) {
		t.Fatalf("admitted = %v, want %v", names, want)
	}

	bySpec := map[string]InstanceSpec{}
	for _, s := range got {
		bySpec[s.Type] = s
	}
	wantSpecs := map[string]InstanceSpec{
		"t9g.medium":  {Type: "t9g.medium", CPU: 2, RAM: 4, Arch: archARM64, Family: "t9g", Gen: 9},
		"c8gd.xlarge": {Type: "c8gd.xlarge", CPU: 4, RAM: 8, Arch: archARM64, Family: "c8gd", Gen: 8},
		"c7a.large":   {Type: "c7a.large", CPU: 2, RAM: 4, Arch: archAMD64, Family: "c7a", Gen: 7},
		"m8a.medium":  {Type: "m8a.medium", CPU: 1, RAM: 4, Arch: archAMD64, Family: "m8a", Gen: 8},
	}
	for typ, w := range wantSpecs {
		if bySpec[typ] != w {
			t.Errorf("%s = %+v, want %+v", typ, bySpec[typ], w)
		}
	}
}

func TestAdmitDiscoveredGenFloorSpansSnapshotAndDiscovery(t *testing.T) {
	got := admitDiscovered(seedCatalog, []types.InstanceTypeInfo{
		armInfo("c11g.xlarge", 4, 8),
		armInfo("c8gd.xlarge", 4, 8),
		armInfo("m9gd.xlarge", 4, 16),
	})
	var names []string
	for _, s := range got {
		names = append(names, s.Type)
	}
	want := []string{"c11g.xlarge", "m9gd.xlarge"}
	if !slices.Equal(names, want) {
		t.Errorf("admitted = %v, want %v (Graviton 11 discovered: floor is 9)", names, want)
	}

	got = admitDiscovered(seedCatalog, []types.InstanceTypeInfo{x86Info("c6a.xlarge", 4, 8), x86Info("c5a.xlarge", 4, 8)})
	if len(got) != 1 || got[0].Type != "c6a.xlarge" {
		t.Errorf("AMD floor from the seed's c8a must admit c6a and drop c5a, got %v", got)
	}
}

func TestSpecFromInfoHandlesMissingFields(t *testing.T) {
	if _, ok := specFromInfo(types.InstanceTypeInfo{InstanceType: "c7a.xlarge"}); ok {
		t.Error("an info without processor, vCPU or memory data must be rejected")
	}
}

func TestIsBurstableFamily(t *testing.T) {
	for fam, want := range map[string]bool{"t3": true, "t4g": true, "t9g": true, "t8i": true, "c7g": false, "m8a": false, "r8g": false, "": false} {
		if got := IsBurstableFamily(fam); got != want {
			t.Errorf("IsBurstableFamily(%q) = %v, want %v", fam, got, want)
		}
	}
}
