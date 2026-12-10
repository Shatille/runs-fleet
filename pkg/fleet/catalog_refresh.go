package fleet

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// InstanceTypesAPI is the EC2 call the catalog is discovered from.
type InstanceTypesAPI interface {
	DescribeInstanceTypes(ctx context.Context, params *ec2.DescribeInstanceTypesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error)
}

const describeInstanceTypesMaxNames = 100

// unresolvable remembers names EnsureInstanceTypes could not admit, so a pool
// pinned to one does not cost an EC2 call per launch. Each catalog refresh
// clears it.
var unresolvable sync.Map

var (
	// ensureFailureBackoff spaces EnsureInstanceTypes lookups after a failed
	// call, so a throttled or denied API is not hit once per launch.
	ensureFailureBackoff = time.Minute
	ensureFailedAt       atomic.Int64
)

func ensureBackingOff() bool {
	failed := ensureFailedAt.Load()
	return failed != 0 && time.Since(time.Unix(0, failed)) < ensureFailureBackoff
}

// RefreshCatalog discovers the region's current-generation instance types and
// merges the eligible ones into the catalog. The catalog only grows: a type
// missing from a later listing stays launchable. On error the catalog is left
// unchanged.
func RefreshCatalog(ctx context.Context, client InstanceTypesAPI) ([]string, error) {
	pager := ec2.NewDescribeInstanceTypesPaginator(client, &ec2.DescribeInstanceTypesInput{
		Filters: []types.Filter{
			{Name: aws.String("current-generation"), Values: []string{"true"}},
			{Name: aws.String("bare-metal"), Values: []string{"false"}},
		},
	})
	var infos []types.InstanceTypeInfo
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to describe instance types: %w", err)
		}
		infos = append(infos, page.InstanceTypes...)
	}
	added := mergeIntoActive(func(prev []InstanceSpec) []InstanceSpec {
		return admitDiscovered(prev, infos)
	})
	unresolvable.Clear()
	ensureFailedAt.Store(0)
	return added, nil
}

// EnsureInstanceTypes looks up any of instanceTypes the catalog does not know
// and merges them, so a type another replica admitted still launches here. It
// skips the generation floor (the other replica already applied it) and makes
// no API call when every type is known. A name EC2 does not recognise is
// skipped; the caller's own "not in catalog" handling then applies. For
// ensureFailureBackoff after a failed call it makes no API call and returns nil.
func EnsureInstanceTypes(ctx context.Context, client InstanceTypesAPI, instanceTypes []string) error {
	known := currentCatalog().byType
	seen := map[string]bool{}
	var missing []types.InstanceType
	for _, t := range instanceTypes {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		if _, skip := unresolvable.Load(t); skip {
			continue
		}
		if _, ok := known[t]; !ok {
			missing = append(missing, types.InstanceType(t))
		}
	}
	if len(missing) == 0 || ensureBackingOff() {
		return nil
	}

	var infos []types.InstanceTypeInfo
	for start := 0; start < len(missing); start += describeInstanceTypesMaxNames {
		batch := missing[start:min(start+describeInstanceTypesMaxNames, len(missing))]
		found, err := describeByName(ctx, client, batch)
		if err != nil {
			ensureFailedAt.Store(time.Now().UnixNano())
			return err
		}
		infos = append(infos, found...)
	}
	ensureFailedAt.Store(0)

	mergeIntoActive(func([]InstanceSpec) []InstanceSpec {
		var specs []InstanceSpec
		for _, info := range infos {
			if spec, ok := specFromInfo(info); ok {
				specs = append(specs, spec)
			}
		}
		return specs
	})
	known = currentCatalog().byType
	for _, t := range missing {
		if _, ok := known[string(t)]; !ok {
			unresolvable.Store(string(t), struct{}{})
		}
	}
	return nil
}

// describeByName falls back to one call per name when EC2 rejects the batch
// for an unknown name, because that error fails the whole request.
func describeByName(ctx context.Context, client InstanceTypesAPI, names []types.InstanceType) ([]types.InstanceTypeInfo, error) {
	out, err := client.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{InstanceTypes: names})
	if err == nil {
		return out.InstanceTypes, nil
	}
	if !isInvalidInstanceType(err) {
		return nil, fmt.Errorf("failed to describe instance types %v: %w", names, err)
	}
	if len(names) == 1 {
		return nil, nil
	}
	var infos []types.InstanceTypeInfo
	for _, name := range names {
		found, err := describeByName(ctx, client, []types.InstanceType{name})
		if err != nil {
			return nil, err
		}
		infos = append(infos, found...)
	}
	return infos, nil
}

func isInvalidInstanceType(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceType"
}
