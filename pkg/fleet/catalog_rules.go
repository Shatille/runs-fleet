package fleet

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

const (
	maxDiscoveredVCPU    = 192
	minDiscoveredRAMGiB  = 4
	defaultGenerationLag = 2
)

var familyPattern = regexp.MustCompile(`^([cmrt])(\d+)([gia]?)(d?)$`)

type familyShape struct {
	class     byte
	gen       int
	vendor    byte
	localDisk bool
}

func parseFamily(family string) (familyShape, bool) {
	m := familyPattern.FindStringSubmatch(family)
	if m == nil {
		return familyShape{}, false
	}
	gen, err := strconv.Atoi(m[2])
	if err != nil {
		return familyShape{}, false
	}
	vendor := byte('i')
	if m[3] != "" {
		vendor = m[3][0]
	}
	return familyShape{class: m[1][0], gen: gen, vendor: vendor, localDisk: m[4] == "d"}, true
}

// IsBurstableFamily reports whether family is a burstable (t-class) family,
// whose price tracks the size tier rather than the vCPU count.
func IsBurstableFamily(family string) bool {
	shape, ok := parseFamily(family)
	return ok && shape.class == 't'
}

func familyOf(instanceType string) string {
	family, _, _ := strings.Cut(instanceType, ".")
	return family
}

func newestGenByVendor(families []string) map[byte]int {
	newest := map[byte]int{}
	for _, f := range families {
		if shape, ok := parseFamily(f); ok && shape.gen > newest[shape.vendor] {
			newest[shape.vendor] = shape.gen
		}
	}
	return newest
}

func specFromInfo(info types.InstanceTypeInfo) (InstanceSpec, bool) {
	name := string(info.InstanceType)
	family, size, ok := strings.Cut(name, ".")
	if !ok || !aws.ToBool(info.CurrentGeneration) || aws.ToBool(info.BareMetal) || strings.HasPrefix(size, "metal") {
		return InstanceSpec{}, false
	}
	if info.ProcessorInfo == nil || info.VCpuInfo == nil || info.MemoryInfo == nil {
		return InstanceSpec{}, false
	}
	var arch string
	switch archs := info.ProcessorInfo.SupportedArchitectures; {
	case slices.Contains(archs, types.ArchitectureTypeX8664):
		arch = archAMD64
	case slices.Contains(archs, types.ArchitectureTypeArm64):
		arch = archARM64
	default:
		return InstanceSpec{}, false
	}
	vcpu := int(aws.ToInt32(info.VCpuInfo.DefaultVCpus))
	if vcpu < 1 || vcpu > maxDiscoveredVCPU {
		return InstanceSpec{}, false
	}
	shape, ok := parseFamily(family)
	if !ok {
		return InstanceSpec{}, false
	}
	ram := float64(aws.ToInt64(info.MemoryInfo.SizeInMiB)) / 1024
	if ram < minDiscoveredRAMGiB {
		return InstanceSpec{}, false
	}
	return InstanceSpec{Type: name, CPU: vcpu, RAM: ram, Arch: arch, Family: family, Gen: shape.gen}, true
}

// admitDiscovered applies the shape rules and the per-vendor generation floor,
// where "newest" spans the snapshot and this discovery so a partial listing
// cannot lower it.
func admitDiscovered(prev []InstanceSpec, infos []types.InstanceTypeInfo) []InstanceSpec {
	families := make([]string, 0, len(prev)+len(infos))
	for _, s := range prev {
		families = append(families, s.Family)
	}
	for _, info := range infos {
		families = append(families, familyOf(string(info.InstanceType)))
	}
	newest := newestGenByVendor(families)

	var admitted []InstanceSpec
	for _, info := range infos {
		spec, ok := specFromInfo(info)
		if !ok {
			continue
		}
		shape, _ := parseFamily(spec.Family)
		if shape.gen < newest[shape.vendor]-defaultGenerationLag {
			continue
		}
		admitted = append(admitted, spec)
	}
	return admitted
}

type classVendor struct {
	class  byte
	vendor byte
}

// defaultFamilies derives the families an unconstrained request may use:
// current c/m families per arch, plus the newest Graviton r family. Each
// (class, vendor) pair follows its own newest generation, so a new c family
// does not retire m or r families. Burstable and local-disk (d) families stay
// opt-in via family=.
func defaultFamilies(specs []InstanceSpec) map[string][]string {
	newest := map[classVendor]int{}
	for _, s := range specs {
		shape, ok := parseFamily(s.Family)
		if !ok || shape.localDisk {
			continue
		}
		key := classVendor{shape.class, shape.vendor}
		newest[key] = max(newest[key], shape.gen)
	}

	byArch := map[string][]string{archAMD64: {}, archARM64: {}}
	seen := map[string]bool{}
	for _, s := range specs {
		if seen[s.Family] {
			continue
		}
		seen[s.Family] = true
		shape, ok := parseFamily(s.Family)
		if !ok || shape.localDisk {
			continue
		}
		top := newest[classVendor{shape.class, shape.vendor}]
		switch {
		case shape.class == 'c' || shape.class == 'm':
			if shape.gen < top-defaultGenerationLag {
				continue
			}
		case shape.class == 'r' && shape.vendor == 'g' && s.Arch == archARM64:
			if shape.gen < top {
				continue
			}
		default:
			continue
		}
		byArch[s.Arch] = append(byArch[s.Arch], s.Family)
	}
	for _, fams := range byArch {
		slices.Sort(fams)
	}
	byArch[""] = append(slices.Clone(byArch[archARM64]), byArch[archAMD64]...)
	return byArch
}
