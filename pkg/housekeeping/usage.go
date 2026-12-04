package housekeeping

import (
	"context"
	"fmt"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/db"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type usageStore interface {
	AddUsageSample(context.Context, db.UsageSample) error
	ListRunningInstanceIDs(context.Context) ([]string, error)
}

// SetUsageStore enables usage history alongside the distributed fleet sampler.
func (t *Tasks) SetUsageStore(store usageStore) { t.usage = store }

func (t *Tasks) recordUsage(ctx context.Context, now time.Time, instances []ec2types.Instance) error {
	if t.usage == nil {
		return nil
	}
	ids, err := t.usage.ListRunningInstanceIDs(ctx)
	if err != nil {
		return fmt.Errorf("usage active jobs unavailable: %w", err)
	}
	if err := t.usage.AddUsageSample(ctx, usageSnapshot(now, instances, ids)); err != nil {
		return fmt.Errorf("record usage: %w", err)
	}
	return nil
}

func usageSnapshot(now time.Time, instances []ec2types.Instance, ids []string) db.UsageSample {
	sample := db.UsageSample{At: now.UTC()}
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = true
	}
	for _, inst := range instances {
		if inst.State == nil || inst.State.Name != ec2types.InstanceStateNameRunning {
			continue
		}
		busy := active[aws.ToString(inst.InstanceId)]
		if busy {
			sample.ActiveJobs++
		}
		cpu := instanceVCPUs(inst)
		if cpu <= 0 {
			sample.Partial = true
			continue
		}
		sample.ProvisionedVCPU += cpu
		if busy {
			sample.AllocatedVCPU += cpu
		}
	}
	return sample
}

func instanceVCPUs(inst ec2types.Instance) int {
	if options := inst.CpuOptions; options != nil {
		cores, threads := aws.ToInt32(options.CoreCount), aws.ToInt32(options.ThreadsPerCore)
		if cores > 0 && threads > 0 {
			return int(cores) * int(threads)
		}
	}
	spec, _ := fleet.GetInstanceSpec(string(inst.InstanceType))
	return spec.CPU
}
