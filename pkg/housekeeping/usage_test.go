package housekeeping

import (
	"context"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/db"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestUsageSnapshotCountsColdStartsAndMissingCapacity(t *testing.T) {
	now := time.Now()
	points := []ec2types.Instance{
		instance("i-cold", "c6i.xlarge", "", "running", true),
		instance("i-idle", "c6i.large", "pool", "running", false),
		instance("i-stop", "c6i.xlarge", "pool", "stopped", false),
	}
	got := usageSnapshot(now, points, []string{"i-cold", "i-stop"})
	if got.ActiveJobs != 1 || got.AllocatedVCPU != 4 || got.ProvisionedVCPU != 6 || got.Partial {
		t.Fatalf("got %+v", got)
	}
	points = append(points, instance("i-new", "unknown.large", "", "running", true))
	if got := usageSnapshot(now, points, []string{"i-new"}); !got.Partial {
		t.Fatalf("unknown type must mark partial: %+v", got)
	}
}

type fakeUsageStore struct{ sample db.UsageSample }

func (s *fakeUsageStore) AddUsageSample(_ context.Context, sample db.UsageSample) error {
	s.sample = sample
	return nil
}
func (s *fakeUsageStore) ListRunningInstanceIDs(context.Context) ([]string, error) {
	return []string{"i-cold"}, nil
}

func TestFleetSamplerRecordsUsage(t *testing.T) {
	store := &fakeFleetCostStore{}
	tasks := fleetCostTasks(t, store, instance("i-cold", "c6i.xlarge", "", "running", true))
	usage := &fakeUsageStore{}
	tasks.SetUsageStore(usage)
	if err := tasks.ExecuteFleetCostSample(context.Background()); err != nil {
		t.Fatal(err)
	}
	if usage.sample.ActiveJobs != 1 {
		t.Fatalf("sample=%+v", usage.sample)
	}
}

func TestUsageUsesConfiguredInstanceCPU(t *testing.T) {
	for _, shape := range []string{"c9g.large", "c6i.xlarge"} {
		runner := instance("i-active", shape, "", "running", false)
		one := int32(1)
		runner.CpuOptions = &ec2types.CpuOptions{CoreCount: &one, ThreadsPerCore: &one}
		sample := usageSnapshot(time.Now(), []ec2types.Instance{runner}, []string{"i-active"})
		if sample.Partial || sample.AllocatedVCPU != 1 || sample.ProvisionedVCPU != 1 {
			t.Fatalf("%s: %+v", shape, sample)
		}
	}
}
