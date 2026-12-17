package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/circuit"
	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

const testInstanceID = "i-123456789"

// mockAPIError implements smithy.APIError so tests can exercise the
// capacity-error classification path.
type mockAPIError struct {
	code    string
	message string
}

func (e *mockAPIError) Error() string                 { return e.message }
func (e *mockAPIError) ErrorCode() string             { return e.code }
func (e *mockAPIError) ErrorMessage() string          { return e.message }
func (e *mockAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }

//nolint:dupl // Intentionally mirrors EC2API interface for testing
type mockEC2Client struct {
	LaunchTemplateAPI
	CreateFleetFunc                   func(ctx context.Context, params *ec2.CreateFleetInput, optFns ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error)
	CreateTagsFunc                    func(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DeleteFleetsFunc                  func(ctx context.Context, params *ec2.DeleteFleetsInput, optFns ...func(*ec2.Options)) (*ec2.DeleteFleetsOutput, error)
	DescribeFleetInstancesFunc        func(ctx context.Context, params *ec2.DescribeFleetInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeFleetInstancesOutput, error)
	DescribeSpotPriceHistoryFunc      func(ctx context.Context, params *ec2.DescribeSpotPriceHistoryInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error)
	DescribeInstanceTypeOfferingsFunc func(ctx context.Context, params *ec2.DescribeInstanceTypeOfferingsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error)
	DescribeInstanceTypesFunc         func(ctx context.Context, params *ec2.DescribeInstanceTypesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error)
	DescribeInstancesFunc             func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	DescribeSubnetsFunc               func(ctx context.Context, params *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	RunInstancesFunc                  func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error)
}

func (m *mockEC2Client) CreateFleet(ctx context.Context, params *ec2.CreateFleetInput, optFns ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
	if m.CreateFleetFunc != nil {
		return m.CreateFleetFunc(ctx, params, optFns...)
	}
	return &ec2.CreateFleetOutput{}, nil
}

func (m *mockEC2Client) CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	if m.CreateTagsFunc != nil {
		return m.CreateTagsFunc(ctx, params, optFns...)
	}
	return &ec2.CreateTagsOutput{}, nil
}

func (m *mockEC2Client) DeleteFleets(ctx context.Context, params *ec2.DeleteFleetsInput, optFns ...func(*ec2.Options)) (*ec2.DeleteFleetsOutput, error) {
	if m.DeleteFleetsFunc != nil {
		return m.DeleteFleetsFunc(ctx, params, optFns...)
	}
	return &ec2.DeleteFleetsOutput{}, nil
}

func (m *mockEC2Client) DescribeFleetInstances(ctx context.Context, params *ec2.DescribeFleetInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeFleetInstancesOutput, error) {
	if m.DescribeFleetInstancesFunc != nil {
		return m.DescribeFleetInstancesFunc(ctx, params, optFns...)
	}
	// Default: return one active instance
	return &ec2.DescribeFleetInstancesOutput{
		ActiveInstances: []types.ActiveInstance{
			{InstanceId: aws.String(testInstanceID)},
		},
	}, nil
}

func (m *mockEC2Client) DescribeSpotPriceHistory(ctx context.Context, params *ec2.DescribeSpotPriceHistoryInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error) {
	if m.DescribeSpotPriceHistoryFunc != nil {
		return m.DescribeSpotPriceHistoryFunc(ctx, params, optFns...)
	}
	// Default: return arm64 as cheaper
	return &ec2.DescribeSpotPriceHistoryOutput{
		SpotPriceHistory: []types.SpotPrice{
			{InstanceType: types.InstanceTypeT4gMedium, SpotPrice: aws.String("0.0101")},
			{InstanceType: types.InstanceTypeC7gXlarge, SpotPrice: aws.String("0.0435")},
		},
	}, nil
}

func (m *mockEC2Client) DescribeInstanceTypeOfferings(ctx context.Context, params *ec2.DescribeInstanceTypeOfferingsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
	if m.DescribeInstanceTypeOfferingsFunc != nil {
		return m.DescribeInstanceTypeOfferingsFunc(ctx, params, optFns...)
	}
	// Default: return common instance types as available
	return &ec2.DescribeInstanceTypeOfferingsOutput{
		InstanceTypeOfferings: []types.InstanceTypeOffering{
			{InstanceType: types.InstanceTypeT4gMedium},
			{InstanceType: types.InstanceTypeT4gLarge},
			{InstanceType: types.InstanceTypeC7gXlarge},
			{InstanceType: types.InstanceTypeC7g2xlarge},
			{InstanceType: types.InstanceTypeM7gXlarge},
			{InstanceType: types.InstanceTypeT3Medium},
			{InstanceType: types.InstanceTypeC6iXlarge},
		},
	}, nil
}

func (m *mockEC2Client) DescribeInstanceTypes(ctx context.Context, params *ec2.DescribeInstanceTypesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
	if m.DescribeInstanceTypesFunc != nil {
		return m.DescribeInstanceTypesFunc(ctx, params, optFns...)
	}
	return &ec2.DescribeInstanceTypesOutput{}, nil
}

func (m *mockEC2Client) DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if m.DescribeInstancesFunc != nil {
		return m.DescribeInstancesFunc(ctx, params, optFns...)
	}
	return &ec2.DescribeInstancesOutput{}, nil
}

func (m *mockEC2Client) DescribeSubnets(ctx context.Context, params *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	if m.DescribeSubnetsFunc != nil {
		return m.DescribeSubnetsFunc(ctx, params, optFns...)
	}
	// Default: map each requested subnet to a distinct AZ (one subnet per AZ),
	// so callers that supply 1:1 subnet/AZ topologies see no deduplication.
	subnets := make([]types.Subnet, 0, len(params.SubnetIds))
	for i, id := range params.SubnetIds {
		subnets = append(subnets, types.Subnet{
			SubnetId:         aws.String(id),
			AvailabilityZone: aws.String(fmt.Sprintf("az-%d", i)),
		})
	}
	return &ec2.DescribeSubnetsOutput{Subnets: subnets}, nil
}

func (m *mockEC2Client) RunInstances(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
	if m.RunInstancesFunc != nil {
		return m.RunInstancesFunc(ctx, params, optFns...)
	}
	return &ec2.RunInstancesOutput{}, nil
}

type mockCircuitBreaker struct {
	checkFunc func(ctx context.Context, instanceType string) (circuit.State, error)
}

func (m *mockCircuitBreaker) CheckCircuit(ctx context.Context, instanceType string) (circuit.State, error) {
	return m.checkFunc(ctx, instanceType)
}

func TestCreateFleet(t *testing.T) {
	tests := []struct {
		name             string
		spec             *LaunchSpec
		config           *config.Config
		wantSpot         bool
		wantOnDemand     bool
		wantInstanceType string
		wantPool         string
	}{
		{
			name: "Spot Request",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantSpot:         true,
			wantInstanceType: "t4g.medium",
		},
		{
			name: "With Pool",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
				Pool:         "default",
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantSpot:         true,
			wantInstanceType: "t4g.medium",
			wantPool:         "default",
		},
		{
			name: "Explicit On-Demand",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "c7g.xlarge",
				SubnetID:     "subnet-1",
				Spot:         false,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantOnDemand:     true,
			wantInstanceType: "c7g.xlarge",
		},
		{
			name: "Spot Disabled Globally",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
			},
			config: &config.Config{
				SpotEnabled: false,
			},
			wantOnDemand:     true,
			wantInstanceType: "t4g.medium",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockEC2Client{
				CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
					if len(params.LaunchTemplateConfigs) > 0 && len(params.LaunchTemplateConfigs[0].Overrides) > 0 {
						gotType := params.LaunchTemplateConfigs[0].Overrides[0].InstanceType
						if string(gotType) != tt.wantInstanceType {
							t.Errorf("InstanceType = %v, want %v", gotType, tt.wantInstanceType)
						}
					}

					if tt.wantSpot {
						if params.TargetCapacitySpecification.DefaultTargetCapacityType != types.DefaultTargetCapacityTypeSpot {
							t.Errorf("TargetCapacityType = %v, want Spot", params.TargetCapacitySpecification.DefaultTargetCapacityType)
						}
					} else if tt.wantOnDemand {
						if params.TargetCapacitySpecification.DefaultTargetCapacityType != types.DefaultTargetCapacityTypeOnDemand {
							t.Errorf("TargetCapacityType = %v, want OnDemand", params.TargetCapacitySpecification.DefaultTargetCapacityType)
						}
					}

					if tt.wantPool != "" {
						found := false
						for _, tagSpec := range params.TagSpecifications {
							for _, tag := range tagSpec.Tags {
								if aws.ToString(tag.Key) == "runs-fleet:pool" && aws.ToString(tag.Value) == tt.wantPool {
									found = true
									break
								}
							}
						}
						if !found {
							t.Errorf("Pool tag not found or incorrect, want pool=%s", tt.wantPool)
						}
					}

					return &ec2.CreateFleetOutput{
						Instances: []types.CreateFleetInstance{
							{
								InstanceIds: []string{testInstanceID},
							},
						},
					}, nil
				},
			}

			manager := &Manager{
				ec2Client: mock,
				config:    tt.config,
			}

			instanceIDs, err := manager.CreateFleet(context.Background(), tt.spec)
			if err != nil {
				t.Errorf("CreateFleet() error = %v", err)
			}
			if len(instanceIDs) != 1 {
				t.Errorf("CreateFleet() returned %d instance IDs, want 1", len(instanceIDs))
			}
			if len(instanceIDs) > 0 && instanceIDs[0] != testInstanceID {
				t.Errorf("CreateFleet() returned instance ID %s, want testInstanceID", instanceIDs[0])
			}
		})
	}
}

func TestCreateFleet_Errors(t *testing.T) {
	tests := []struct {
		name    string
		spec    *LaunchSpec
		config  *config.Config
		mock    *mockEC2Client
		wantErr string
	}{
		{
			name: "API error",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			mock: &mockEC2Client{
				CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
					return nil, errors.New("aws api error")
				},
			},
			wantErr: "failed to create fleet",
		},
		{
			name: "Fleet creation errors",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			mock: &mockEC2Client{
				CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
					return &ec2.CreateFleetOutput{
						Errors: []types.CreateFleetError{
							{
								ErrorMessage: aws.String("insufficient capacity"),
							},
						},
					}, nil
				},
			},
			wantErr: "fleet creation had errors: insufficient capacity",
		},
		{
			name: "Fleet creation errors with nil message",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			mock: &mockEC2Client{
				CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
					return &ec2.CreateFleetOutput{
						Errors: []types.CreateFleetError{
							{
								ErrorMessage: nil,
							},
						},
					}, nil
				},
			},
			wantErr: "fleet creation had errors: unknown error",
		},
		{
			name: "No instances created",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			mock: &mockEC2Client{
				CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
					return &ec2.CreateFleetOutput{
						Instances: []types.CreateFleetInstance{},
					}, nil
				},
			},
			wantErr: "no instances were created",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &Manager{
				ec2Client: tt.mock,
				config:    tt.config,
			}

			instanceIDs, err := manager.CreateFleet(context.Background(), tt.spec)
			if err == nil {
				t.Fatalf("CreateFleet() expected error containing %q, got nil", tt.wantErr)
			}
			if instanceIDs != nil {
				t.Errorf("CreateFleet() returned non-nil instance IDs on error: %v", instanceIDs)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("CreateFleet() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCreateFleet_MultipleInstances(t *testing.T) {
	mock := &mockEC2Client{
		CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
			return &ec2.CreateFleetOutput{
				Instances: []types.CreateFleetInstance{
					{InstanceIds: []string{"i-aaa", "i-bbb"}},
					{InstanceIds: []string{"i-ccc"}},
				},
			}, nil
		},
	}

	manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}}
	spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true}

	instanceIDs, err := manager.CreateFleet(context.Background(), spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(instanceIDs) != 3 {
		t.Fatalf("expected 3 instance IDs, got %d: %v", len(instanceIDs), instanceIDs)
	}
	want := []string{"i-aaa", "i-bbb", "i-ccc"}
	for i, id := range instanceIDs {
		if id != want[i] {
			t.Errorf("instanceIDs[%d] = %q, want %q", i, id, want[i])
		}
	}
}

func TestCreateFleet_MultipleErrors(t *testing.T) {
	mock := &mockEC2Client{
		CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
			return &ec2.CreateFleetOutput{
				Errors: []types.CreateFleetError{
					{ErrorMessage: aws.String("insufficient capacity in az-1")},
					{ErrorMessage: aws.String("price too low in az-2")},
					{ErrorMessage: nil},
				},
			}, nil
		},
	}

	manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}}
	spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true}

	_, err := manager.CreateFleet(context.Background(), spec)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "insufficient capacity in az-1") {
		t.Errorf("error should contain first error message, got: %v", err)
	}
	if !strings.Contains(err.Error(), "price too low in az-2") {
		t.Errorf("error should contain second error message, got: %v", err)
	}
	if !strings.Contains(err.Error(), "unknown error") {
		t.Errorf("error should contain 'unknown error' for nil message, got: %v", err)
	}
}

func TestCreateFleet_CircuitBreaker(t *testing.T) {
	t.Run("Open circuit forces on-demand", func(t *testing.T) {
		var capturedCapType types.DefaultTargetCapacityType
		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				capturedCapType = params.TargetCapacitySpecification.DefaultTargetCapacityType
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}},
				}, nil
			},
		}

		cb := &mockCircuitBreaker{
			checkFunc: func(_ context.Context, _ string) (circuit.State, error) {
				return circuit.StateOpen, nil
			},
		}

		manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}, circuitBreaker: cb}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true}

		_, err := manager.CreateFleet(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if capturedCapType != types.DefaultTargetCapacityTypeOnDemand {
			t.Errorf("CapacityType = %v, want OnDemand when circuit breaker is open", capturedCapType)
		}
	})

	t.Run("Closed circuit uses spot", func(t *testing.T) {
		var capturedCapType types.DefaultTargetCapacityType
		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				capturedCapType = params.TargetCapacitySpecification.DefaultTargetCapacityType
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}},
				}, nil
			},
		}

		cb := &mockCircuitBreaker{
			checkFunc: func(_ context.Context, _ string) (circuit.State, error) {
				return circuit.StateClosed, nil
			},
		}

		manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}, circuitBreaker: cb}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true}

		_, err := manager.CreateFleet(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if capturedCapType != types.DefaultTargetCapacityTypeSpot {
			t.Errorf("CapacityType = %v, want Spot when circuit breaker is closed", capturedCapType)
		}
	})

	t.Run("Circuit breaker error defaults to spot", func(t *testing.T) {
		var capturedCapType types.DefaultTargetCapacityType
		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				capturedCapType = params.TargetCapacitySpecification.DefaultTargetCapacityType
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}},
				}, nil
			},
		}

		cb := &mockCircuitBreaker{
			checkFunc: func(_ context.Context, _ string) (circuit.State, error) {
				return circuit.StateClosed, errors.New("dynamo error")
			},
		}

		manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}, circuitBreaker: cb}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true}

		_, err := manager.CreateFleet(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if capturedCapType != types.DefaultTargetCapacityTypeSpot {
			t.Errorf("CapacityType = %v, want Spot when circuit breaker errors", capturedCapType)
		}
	})

	t.Run("Nil circuit breaker uses spot", func(t *testing.T) {
		var capturedCapType types.DefaultTargetCapacityType
		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				capturedCapType = params.TargetCapacitySpecification.DefaultTargetCapacityType
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}},
				}, nil
			},
		}

		manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}, circuitBreaker: nil}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true}

		_, err := manager.CreateFleet(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if capturedCapType != types.DefaultTargetCapacityTypeSpot {
			t.Errorf("CapacityType = %v, want Spot when no circuit breaker", capturedCapType)
		}
	})
}

func TestCreateFleet_TagSpecUsesInstanceType(t *testing.T) {
	var capturedTagSpecs []types.TagSpecification
	mock := &mockEC2Client{
		CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
			capturedTagSpecs = params.TagSpecifications
			return &ec2.CreateFleetOutput{
				Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}},
			}, nil
		},
	}

	manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}}
	spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true, Pool: "test"}

	_, err := manager.CreateFleet(context.Background(), spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(capturedTagSpecs) != 1 {
		t.Fatalf("expected 1 TagSpecification, got %d", len(capturedTagSpecs))
	}
	if capturedTagSpecs[0].ResourceType != types.ResourceTypeInstance {
		t.Errorf("ResourceType = %v, want instance", capturedTagSpecs[0].ResourceType)
	}
}

func TestGetLaunchTemplateForArch(t *testing.T) {
	tests := []struct {
		name     string
		config   *config.Config
		arch     string
		expected string
	}{
		{
			name:     "ARM64",
			config:   &config.Config{},
			arch:     "arm64",
			expected: "runs-fleet-runner-arm64",
		},
		{
			name:     "amd64",
			config:   &config.Config{},
			arch:     "amd64",
			expected: "runs-fleet-runner-amd64",
		},
		{
			name:     "Custom base name ARM64",
			config:   &config.Config{LaunchTemplateName: "custom-runner"},
			arch:     "arm64",
			expected: "custom-runner-arm64",
		},
		{
			name:     "Custom base name amd64",
			config:   &config.Config{LaunchTemplateName: "custom-runner"},
			arch:     "amd64",
			expected: "custom-runner-amd64",
		},
		{
			name:     "Empty arch defaults to arm64",
			config:   &config.Config{},
			arch:     "",
			expected: "runs-fleet-runner-arm64",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{config: tt.config}
			got := m.getLaunchTemplateForArch(tt.arch)
			if got != tt.expected {
				t.Errorf("getLaunchTemplateForArch() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestCreateFleet_Storage(t *testing.T) {
	tests := []struct {
		name           string
		spec           *LaunchSpec
		config         *config.Config
		wantStorageGiB int32
		wantNoStorage  bool
	}{
		{
			name: "Custom storage 100 GiB",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
				StorageGiB:   100,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantStorageGiB: 100,
		},
		{
			name: "Large storage 500 GiB",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "c7g.xlarge",
				SubnetID:     "subnet-1",
				Spot:         true,
				StorageGiB:   500,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantStorageGiB: 500,
		},
		{
			name: "No storage specified (use launch template default)",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "t4g.medium",
				SubnetID:     "subnet-1",
				Spot:         true,
				StorageGiB:   0,
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantNoStorage: true,
		},
		{
			name: "Storage with on-demand",
			spec: &LaunchSpec{
				RunID:        12345,
				InstanceType: "c7g.xlarge",
				SubnetID:     "subnet-1",
				Spot:         false,
				StorageGiB:   200,
				Arch:         "arm64",
			},
			config: &config.Config{
				SpotEnabled: true,
			},
			wantStorageGiB: 200,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockEC2Client{
				CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
					if len(params.LaunchTemplateConfigs) > 0 && len(params.LaunchTemplateConfigs[0].Overrides) > 0 {
						override := params.LaunchTemplateConfigs[0].Overrides[0]

						if tt.wantNoStorage {
							if len(override.BlockDeviceMappings) > 0 {
								t.Errorf("BlockDeviceMappings should be empty when StorageGiB=0")
							}
						} else {
							if len(override.BlockDeviceMappings) == 0 {
								t.Errorf("BlockDeviceMappings should not be empty when StorageGiB=%d", tt.wantStorageGiB)
							} else {
								bdm := override.BlockDeviceMappings[0]
								if aws.ToString(bdm.DeviceName) != "/dev/xvda" {
									t.Errorf("DeviceName = %v, want /dev/xvda", aws.ToString(bdm.DeviceName))
								}
								if bdm.Ebs == nil {
									t.Error("Ebs block device settings should not be nil")
								} else {
									if aws.ToInt32(bdm.Ebs.VolumeSize) != tt.wantStorageGiB {
										t.Errorf("VolumeSize = %d, want %d", aws.ToInt32(bdm.Ebs.VolumeSize), tt.wantStorageGiB)
									}
									if bdm.Ebs.VolumeType != types.VolumeTypeGp3 {
										t.Errorf("VolumeType = %v, want gp3", bdm.Ebs.VolumeType)
									}
									if !aws.ToBool(bdm.Ebs.DeleteOnTermination) {
										t.Error("DeleteOnTermination should be true")
									}
									if !aws.ToBool(bdm.Ebs.Encrypted) {
										t.Error("Encrypted should be true")
									}
								}
							}
						}
					}

					return &ec2.CreateFleetOutput{
						Instances: []types.CreateFleetInstance{
							{
								InstanceIds: []string{testInstanceID},
							},
						},
					}, nil
				},
			}

			manager := &Manager{
				ec2Client: mock,
				config:    tt.config,
			}

			_, err := manager.CreateFleet(context.Background(), tt.spec)
			if err != nil {
				t.Errorf("CreateFleet() error = %v", err)
			}
		})
	}
}

func TestCreateFleet_CreateTagsFallback(t *testing.T) {
	t.Run("applies tags after fleet creation", func(t *testing.T) {
		var createTagsCalled bool
		var taggedResources []string
		var appliedTags []types.Tag

		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{
						{InstanceIds: []string{"i-abc", "i-def"}},
					},
				}, nil
			},
			CreateTagsFunc: func(_ context.Context, params *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
				createTagsCalled = true
				taggedResources = params.Resources
				appliedTags = params.Tags
				return &ec2.CreateTagsOutput{}, nil
			},
		}

		manager := &Manager{ec2Client: mock, config: &config.Config{}}
		ids, err := manager.CreateFleet(context.Background(), &LaunchSpec{
			RunID:        12345,
			InstanceType: "t4g.medium",
			SubnetID:     "subnet-1",
		})
		if err != nil {
			t.Fatalf("CreateFleet() error = %v", err)
		}
		if len(ids) != 2 {
			t.Fatalf("got %d instances, want 2", len(ids))
		}
		if !createTagsCalled {
			t.Fatal("CreateTags was not called after fleet creation")
		}
		if len(taggedResources) != 2 || taggedResources[0] != "i-abc" || taggedResources[1] != "i-def" {
			t.Errorf("tagged resources = %v, want [i-abc i-def]", taggedResources)
		}
		hasManagedTag := false
		for _, tag := range appliedTags {
			if aws.ToString(tag.Key) == "runs-fleet:managed" && aws.ToString(tag.Value) == "true" {
				hasManagedTag = true
			}
		}
		if !hasManagedTag {
			t.Error("CreateTags missing runs-fleet:managed=true tag")
		}
	})

	t.Run("succeeds even if CreateTags fails", func(t *testing.T) {
		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, _ *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{
						{InstanceIds: []string{testInstanceID}},
					},
				}, nil
			},
			CreateTagsFunc: func(_ context.Context, _ *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
				return nil, errors.New("access denied")
			},
		}

		manager := &Manager{ec2Client: mock, config: &config.Config{}}
		ids, err := manager.CreateFleet(context.Background(), &LaunchSpec{
			RunID:        12345,
			InstanceType: "t4g.medium",
			SubnetID:     "subnet-1",
		})
		if err != nil {
			t.Fatalf("CreateFleet() should succeed despite CreateTags failure, got error = %v", err)
		}
		if len(ids) != 1 {
			t.Fatalf("got %d instances, want 1", len(ids))
		}
	})
}

func TestBuildTags(t *testing.T) {
	tests := []struct {
		name       string
		config     *config.Config
		spec       *LaunchSpec
		wantTags   map[string]string
		wantAbsent []string
	}{
		{
			name:   "Basic tags",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
			},
		},
		{
			name:   "With pool",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID: 12345,
				Pool:  "default",
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner-default",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"runs-fleet:pool":    "default",
			},
		},
		{
			name: "With custom tags",
			config: &config.Config{
				Tags: map[string]string{
					"team":        "platform",
					"project":     "ci-runners",
					"cost-center": "engineering",
				},
			},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"team":               "platform",
				"project":            "ci-runners",
				"cost-center":        "engineering",
			},
		},
		{
			name:   "With arch",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID: 12345,
				Arch:  "arm64",
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"runs-fleet:arch":    "arm64",
			},
		},
		{
			name:   "Cold-start with repo and conditions",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID:      12345,
				Repo:       "org/myapp",
				Arch:       "arm64",
				Conditions: "arm64-cpu4",
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner-myapp-arm64-cpu4",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"runs-fleet:arch":    "arm64",
				"Role":               "org/myapp",
			},
		},
		{
			name:   "Empty pool should not create tag",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID: 12345,
				Pool:  "",
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
			},
			wantAbsent: []string{"runs-fleet:pool"},
		},
		{
			name: "With config-based tags",
			config: &config.Config{
				RunnerImage:         "ghcr.io/org/runner:latest",
				TerminationQueueURL: "https://sqs.us-west-2.amazonaws.com/123/term-queue",
			},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":                             "runs-fleet-runner",
				"runs-fleet:run-id":                "12345",
				"runs-fleet:managed":               "true",
				"runs-fleet:runner-image":          "ghcr.io/org/runner:latest",
				"runs-fleet:termination-queue-url": "https://sqs.us-west-2.amazonaws.com/123/term-queue",
			},
		},
		{
			name:   "Empty config values should not create tags",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
			},
			wantAbsent: []string{
				"runs-fleet:runner-image",
				"runs-fleet:termination-queue-url",
			},
		},
		{
			name:   "Cost-attribution tags default with empty config keys",
			config: &config.Config{},
			spec: &LaunchSpec{
				RunID: 12345,
				Repo:  "org/myapp",
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner-myapp",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"Role":               "org/myapp",
				"Application":        "runs-fleet",
				"Service":            "runner",
			},
		},
		{
			name: "Cost-attribution tags use configured custom keys with default values",
			config: &config.Config{
				TagKeyApplication: "cost:application",
				TagKeyService:     "cost:service",
			},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"cost:application":   "runs-fleet",
				"cost:service":       "runner",
			},
			wantAbsent: []string{"Application", "Service"},
		},
		{
			name: "Cost-attribution tags use default keys with configured custom values",
			config: &config.Config{
				TagValueApplication: "my-org-infra",
				TagValueService:     "ci-runner",
			},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"Application":        "my-org-infra",
				"Service":            "ci-runner",
			},
		},
		{
			name: "Cost-attribution tags use fully configured custom keys and values",
			config: &config.Config{
				TagKeyApplication:   "cost:application",
				TagValueApplication: "my-org-infra",
				TagKeyService:       "cost:service",
				TagValueService:     "ci-runner",
			},
			spec: &LaunchSpec{
				RunID: 12345,
			},
			wantTags: map[string]string{
				"Name":               "runs-fleet-runner",
				"runs-fleet:run-id":  "12345",
				"runs-fleet:managed": "true",
				"cost:application":   "my-org-infra",
				"cost:service":       "ci-runner",
			},
			wantAbsent: []string{"Application", "Service"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{config: tt.config}
			tags := m.buildTags(tt.spec)

			// Convert to map for easier checking
			tagMap := make(map[string]string)
			for _, tag := range tags {
				tagMap[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
			}

			// Check expected tags exist
			for wantKey, wantValue := range tt.wantTags {
				if gotValue, exists := tagMap[wantKey]; !exists {
					t.Errorf("tag %q not found", wantKey)
				} else if gotValue != wantValue {
					t.Errorf("tag %q = %q, want %q", wantKey, gotValue, wantValue)
				}
			}

			// Check absent tags
			for _, absentKey := range tt.wantAbsent {
				if _, exists := tagMap[absentKey]; exists {
					t.Errorf("tag %q should not exist", absentKey)
				}
			}
		})
	}
}

// tagSpecMap flattens the instance TagSpecifications into a key->value map.
func tagSpecMap(t *testing.T, specs []types.TagSpecification) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, ts := range specs {
		if ts.ResourceType != types.ResourceTypeInstance {
			continue
		}
		for _, tag := range ts.Tags {
			out[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
	}
	return out
}

// TestCostAttributionTagsCoverBothPaths asserts the Application/Service cost
// tags reach the AWS request layer for both runner-creation paths: cold-start
// CreateFleet (TagSpecifications + the CreateTags fallback) and warm-pool
// CreateOnDemandInstance (RunInstances TagSpecifications).
func TestCostAttributionTagsCoverBothPaths(t *testing.T) {
	assertCostTags := func(t *testing.T, tags map[string]string) {
		t.Helper()
		if got := tags["Application"]; got != "runs-fleet" {
			t.Errorf("Application tag = %q, want %q", got, "runs-fleet")
		}
		if got := tags["Service"]; got != "runner" {
			t.Errorf("Service tag = %q, want %q", got, "runner")
		}
	}

	t.Run("cold-start CreateFleet", func(t *testing.T) {
		var fleetTagSpecs []types.TagSpecification
		var createTagsTags []types.Tag
		mock := &mockEC2Client{
			CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
				fleetTagSpecs = params.TagSpecifications
				return &ec2.CreateFleetOutput{
					Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}},
				}, nil
			},
			CreateTagsFunc: func(_ context.Context, params *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
				createTagsTags = params.Tags
				return &ec2.CreateTagsOutput{}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{SpotEnabled: true}}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Spot: true, Pool: "test"}

		if _, err := manager.CreateFleet(context.Background(), spec); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		assertCostTags(t, tagSpecMap(t, fleetTagSpecs))

		createTagsMap := make(map[string]string)
		for _, tag := range createTagsTags {
			createTagsMap[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		assertCostTags(t, createTagsMap)
	})

	t.Run("warm-pool CreateOnDemandInstance", func(t *testing.T) {
		var runTagSpecs []types.TagSpecification
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				runTagSpecs = params.TagSpecifications
				return &ec2.RunInstancesOutput{
					Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
				}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}
		spec := &LaunchSpec{RunID: 12345, InstanceType: "t4g.medium", SubnetID: "subnet-1", Pool: "default", Arch: "arm64"}

		if _, err := manager.CreateOnDemandInstance(context.Background(), spec); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		assertCostTags(t, tagSpecMap(t, runTagSpecs))
	})

	t.Run("custom configured keys reach RunInstances", func(t *testing.T) {
		var runTagSpecs []types.TagSpecification
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				runTagSpecs = params.TagSpecifications
				return &ec2.RunInstancesOutput{
					Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
				}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{
			LaunchTemplateName: "runs-fleet-runner",
			TagKeyApplication:  "cost:application",
			TagKeyService:      "cost:service",
		}}
		spec := &LaunchSpec{RunID: 12345, InstanceType: "t4g.medium", SubnetID: "subnet-1", Pool: "default", Arch: "arm64"}

		if _, err := manager.CreateOnDemandInstance(context.Background(), spec); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		tags := tagSpecMap(t, runTagSpecs)
		if got := tags["cost:application"]; got != "runs-fleet" {
			t.Errorf("cost:application tag = %q, want %q", got, "runs-fleet")
		}
		if got := tags["cost:service"]; got != "runner" {
			t.Errorf("cost:service tag = %q, want %q", got, "runner")
		}
		if _, exists := tags["Application"]; exists {
			t.Error("default Application tag should not exist when custom key configured")
		}
		if _, exists := tags["Service"]; exists {
			t.Error("default Service tag should not exist when custom key configured")
		}
	})
}

func TestGetPrimaryInstanceType(t *testing.T) {
	tests := []struct {
		name string
		spec *LaunchSpec
		want string
	}{
		{
			name: "Uses first from InstanceTypes array",
			spec: &LaunchSpec{
				InstanceTypes: []string{"c7g.xlarge", "t4g.medium"},
				InstanceType:  "fallback.type",
			},
			want: "c7g.xlarge",
		},
		{
			name: "Falls back to InstanceType when array empty",
			spec: &LaunchSpec{
				InstanceTypes: []string{},
				InstanceType:  "t4g.medium",
			},
			want: "t4g.medium",
		},
		{
			name: "Falls back to InstanceType when array nil",
			spec: &LaunchSpec{
				InstanceTypes: nil,
				InstanceType:  "c7g.large",
			},
			want: "c7g.large",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{}
			got := m.getPrimaryInstanceType(tt.spec)
			if got != tt.want {
				t.Errorf("getPrimaryInstanceType() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestManager_SpotPrice(t *testing.T) {
	var calls int
	mock := &mockEC2Client{
		DescribeSpotPriceHistoryFunc: func(_ context.Context, params *ec2.DescribeSpotPriceHistoryInput, _ ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error) {
			calls++
			prices := make([]types.SpotPrice, 0, len(params.InstanceTypes))
			for _, it := range params.InstanceTypes {
				if string(it) == "c7g.xlarge" {
					prices = append(prices, types.SpotPrice{InstanceType: it, SpotPrice: aws.String("0.042")})
				}
			}
			return &ec2.DescribeSpotPriceHistoryOutput{SpotPriceHistory: prices}, nil
		},
	}
	m := &Manager{ec2Client: mock}

	price, ok := m.SpotPrice(context.Background(), "c7g.xlarge")
	if !ok || price != 0.042 {
		t.Fatalf("SpotPrice(c7g.xlarge) = %v, %v; want 0.042, true", price, ok)
	}

	// Second lookup of a cached type must not hit the API again.
	if _, _ = m.SpotPrice(context.Background(), "c7g.xlarge"); calls != 1 {
		t.Errorf("expected 1 API call (cached), got %d", calls)
	}

	// A type with no spot history returns not-found so callers can fall back.
	callsBefore := calls
	if price, ok := m.SpotPrice(context.Background(), "x9z.unknown"); ok || price != 0 {
		t.Errorf("SpotPrice(unknown) = %v, %v; want 0, false", price, ok)
	}
	if calls != callsBefore+1 {
		t.Errorf("expected exactly one API call for the unknown type, got %d", calls-callsBefore)
	}
	// Within the same window the absent type is negatively cached and not re-queried.
	if _, _ = m.SpotPrice(context.Background(), "x9z.unknown"); calls != callsBefore+1 {
		t.Errorf("expected no re-query for negatively-cached type, got %d extra calls", calls-callsBefore-1)
	}
}

func TestManager_SpotPrice_TransientErrorNotNegativelyCached(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	mock := &mockEC2Client{
		DescribeSpotPriceHistoryFunc: func(_ context.Context, params *ec2.DescribeSpotPriceHistoryInput, _ ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error) {
			if fail.Load() {
				return nil, errors.New("throttled")
			}
			prices := make([]types.SpotPrice, 0, len(params.InstanceTypes))
			for _, it := range params.InstanceTypes {
				prices = append(prices, types.SpotPrice{InstanceType: it, SpotPrice: aws.String("0.042")})
			}
			return &ec2.DescribeSpotPriceHistoryOutput{SpotPriceHistory: prices}, nil
		},
	}
	m := &Manager{ec2Client: mock}

	// API error → not found, and must NOT be negatively cached.
	if _, ok := m.SpotPrice(context.Background(), "c7g.xlarge"); ok {
		t.Fatal("expected not-found while the API is erroring")
	}
	// Once the API recovers, the next lookup must retry rather than serve the
	// negative cache.
	fail.Store(false)
	if price, ok := m.SpotPrice(context.Background(), "c7g.xlarge"); !ok || price != 0.042 {
		t.Errorf("after recovery SpotPrice = %v, %v; want 0.042, true", price, ok)
	}
}

func TestManager_SpotPrice_ConcurrentSingleFetch(t *testing.T) {
	var calls int32
	mock := &mockEC2Client{
		DescribeSpotPriceHistoryFunc: func(_ context.Context, params *ec2.DescribeSpotPriceHistoryInput, _ ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error) {
			atomic.AddInt32(&calls, 1)
			prices := make([]types.SpotPrice, 0, len(params.InstanceTypes))
			for _, it := range params.InstanceTypes {
				prices = append(prices, types.SpotPrice{InstanceType: it, SpotPrice: aws.String("0.042")})
			}
			return &ec2.DescribeSpotPriceHistoryOutput{SpotPriceHistory: prices}, nil
		},
	}
	m := &Manager{ec2Client: mock}

	// Concurrent lookups of the same cold type must coalesce to a single API call.
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if price, ok := m.SpotPrice(context.Background(), "c7g.xlarge"); !ok || price != 0.042 {
				t.Errorf("SpotPrice = %v, %v; want 0.042, true", price, ok)
			}
		})
	}
	wg.Wait()

	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("expected exactly 1 API call for concurrent same-type lookups, got %d", n)
	}
}

func TestBuildLaunchTemplateConfigs(t *testing.T) {
	// Mock EC2 client that returns arm64 as cheaper
	mockClient := &mockEC2Client{
		DescribeSpotPriceHistoryFunc: func(_ context.Context, params *ec2.DescribeSpotPriceHistoryInput, _ ...func(*ec2.Options)) (*ec2.DescribeSpotPriceHistoryOutput, error) {
			prices := []types.SpotPrice{}
			for _, instType := range params.InstanceTypes {
				price := "0.10" // Default AMD64 price
				if strings.HasPrefix(string(instType), "t4g") || strings.HasPrefix(string(instType), "c7g") || strings.HasPrefix(string(instType), "m7g") {
					price = "0.05" // ARM64 is cheaper
				}
				prices = append(prices, types.SpotPrice{InstanceType: instType, SpotPrice: aws.String(price)})
			}
			return &ec2.DescribeSpotPriceHistoryOutput{SpotPriceHistory: prices}, nil
		},
	}

	tests := []struct {
		name              string
		config            *config.Config
		spec              *LaunchSpec
		wantConfigCount   int
		wantTemplateNames []string
		wantErr           bool
		wantErrContains   string
	}{
		{
			name:   "Specified arch creates single config",
			config: &config.Config{},
			spec: &LaunchSpec{
				Arch:          "arm64",
				InstanceTypes: []string{"c7g.xlarge", "t4g.medium"},
				SubnetID:      "subnet-1",
			},
			wantConfigCount:   1,
			wantTemplateNames: []string{"runs-fleet-runner-arm64"},
		},
		{
			name:   "Empty arch with ARM64 only creates single config",
			config: &config.Config{},
			spec: &LaunchSpec{
				Arch:          "",
				InstanceTypes: []string{"c7g.xlarge", "t4g.medium"},
				SubnetID:      "subnet-1",
			},
			wantConfigCount:   1,
			wantTemplateNames: []string{"runs-fleet-runner-arm64"},
		},
		{
			name:   "Empty arch with AMD64 only creates single config",
			config: &config.Config{},
			spec: &LaunchSpec{
				Arch:          "",
				InstanceTypes: []string{"c6i.xlarge", "t3.medium"},
				SubnetID:      "subnet-1",
			},
			wantConfigCount:   1,
			wantTemplateNames: []string{"runs-fleet-runner-amd64"},
		},
		{
			name:   "Empty arch with mixed architectures selects cheapest (arm64)",
			config: &config.Config{},
			spec: &LaunchSpec{
				Arch:          "",
				InstanceTypes: []string{"c7g.xlarge", "t3.medium", "t4g.medium", "c6i.large"},
				SubnetID:      "subnet-1",
			},
			wantConfigCount:   1,
			wantTemplateNames: []string{"runs-fleet-runner-arm64"}, // arm64 is cheaper in mock
		},
		{
			name:   "Empty arch with unknown types returns error",
			config: &config.Config{},
			spec: &LaunchSpec{
				Arch:          "",
				InstanceTypes: []string{"unknown.type"},
				SubnetID:      "subnet-1",
			},
			wantErr:         true,
			wantErrContains: "no instance types available in region",
		},
		{
			name:   "Arch mismatch returns error",
			config: &config.Config{},
			spec: &LaunchSpec{
				Arch:          "arm64",
				InstanceTypes: []string{"t3.medium"}, // AMD64 type with ARM64 arch
				SubnetID:      "subnet-1",
			},
			wantErr:         true,
			wantErrContains: "conflicts with specified arch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{config: tt.config, ec2Client: mockClient}
			configs, err := m.buildLaunchTemplateConfigs(context.Background(), tt.spec)

			if tt.wantErr {
				if err == nil {
					t.Fatal("buildLaunchTemplateConfigs() expected error, got nil")
				}
				if tt.wantErrContains != "" && !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Errorf("buildLaunchTemplateConfigs() error = %q, want error containing %q", err, tt.wantErrContains)
				}
				return
			}

			if err != nil {
				t.Fatalf("buildLaunchTemplateConfigs() unexpected error: %v", err)
			}

			if len(configs) != tt.wantConfigCount {
				t.Errorf("buildLaunchTemplateConfigs() returned %d configs, want %d", len(configs), tt.wantConfigCount)
			}

			if tt.wantTemplateNames != nil {
				for i, wantName := range tt.wantTemplateNames {
					if i < len(configs) {
						gotName := *configs[i].LaunchTemplateSpecification.LaunchTemplateName
						if gotName != wantName {
							t.Errorf("config[%d] template name = %q, want %q", i, gotName, wantName)
						}
					}
				}
			}
		})
	}
}

func TestFilterAvailableInstanceTypes(t *testing.T) {
	tests := []struct {
		name           string
		inputTypes     []string
		availableTypes []string
		wantTypes      []string
		apiError       error
	}{
		{
			name:           "all types available",
			inputTypes:     []string{"t4g.medium", "c7g.xlarge"},
			availableTypes: []string{"t4g.medium", "c7g.xlarge", "m7g.large"},
			wantTypes:      []string{"t4g.medium", "c7g.xlarge"},
		},
		{
			name:           "some types unavailable",
			inputTypes:     []string{"t4g.medium", "c8g.xlarge", "m8g.large"},
			availableTypes: []string{"t4g.medium", "c7g.xlarge"},
			wantTypes:      []string{"t4g.medium"},
		},
		{
			name:           "all types unavailable",
			inputTypes:     []string{"c8g.xlarge", "m8g.large"},
			availableTypes: []string{"t4g.medium", "c7g.xlarge"},
			wantTypes:      nil,
		},
		{
			name:           "API error returns all types",
			inputTypes:     []string{"t4g.medium", "c8g.xlarge"},
			availableTypes: nil,
			apiError:       errors.New("API error"),
			wantTypes:      []string{"t4g.medium", "c8g.xlarge"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := &mockEC2Client{
				DescribeInstanceTypeOfferingsFunc: func(_ context.Context, _ *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
					if tt.apiError != nil {
						return nil, tt.apiError
					}
					offerings := make([]types.InstanceTypeOffering, len(tt.availableTypes))
					for i, t := range tt.availableTypes {
						offerings[i] = types.InstanceTypeOffering{
							InstanceType: types.InstanceType(t),
						}
					}
					return &ec2.DescribeInstanceTypeOfferingsOutput{
						InstanceTypeOfferings: offerings,
					}, nil
				},
			}

			m := &Manager{
				ec2Client: mockClient,
				config:    &config.Config{},
			}

			got := m.filterAvailableInstanceTypes(context.Background(), tt.inputTypes)

			if len(got) != len(tt.wantTypes) {
				t.Errorf("filterAvailableInstanceTypes() got %d types, want %d", len(got), len(tt.wantTypes))
				return
			}
			for i, wantType := range tt.wantTypes {
				if got[i] != wantType {
					t.Errorf("filterAvailableInstanceTypes()[%d] = %q, want %q", i, got[i], wantType)
				}
			}
		})
	}
}

func TestBuildLaunchTemplateConfigs_FiltersUnavailableTypes(t *testing.T) {
	mockClient := &mockEC2Client{
		DescribeInstanceTypeOfferingsFunc: func(_ context.Context, _ *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
			// Only t4g.medium and c7g.xlarge are available, c8g types are not
			return &ec2.DescribeInstanceTypeOfferingsOutput{
				InstanceTypeOfferings: []types.InstanceTypeOffering{
					{InstanceType: types.InstanceTypeT4gMedium},
					{InstanceType: types.InstanceTypeC7gXlarge},
				},
			}, nil
		},
	}

	m := &Manager{
		ec2Client: mockClient,
		config: &config.Config{
			LaunchTemplateName: "test-template",
		},
	}

	spec := &LaunchSpec{
		InstanceTypes: []string{"c8g.xlarge", "t4g.medium", "c7g.xlarge"},
		SubnetID:      "subnet-123",
		Arch:          "arm64",
	}

	configs, err := m.buildLaunchTemplateConfigs(context.Background(), spec)
	if err != nil {
		t.Fatalf("buildLaunchTemplateConfigs() error = %v", err)
	}

	if len(configs) != 1 {
		t.Fatalf("expected 1 config, got %d", len(configs))
	}

	// Should only have t4g.medium and c7g.xlarge (c8g.xlarge filtered out)
	overrides := configs[0].Overrides
	if len(overrides) != 2 {
		t.Errorf("expected 2 overrides (filtered), got %d", len(overrides))
	}

	hasC8g := false
	for _, o := range overrides {
		if strings.HasPrefix(string(o.InstanceType), "c8g") {
			hasC8g = true
		}
	}
	if hasC8g {
		t.Error("c8g instance type should have been filtered out")
	}
}

func TestBuildLaunchTemplateConfigs_AllTypesUnavailable(t *testing.T) {
	mockClient := &mockEC2Client{
		DescribeInstanceTypeOfferingsFunc: func(_ context.Context, _ *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
			// Only t3 types are available
			return &ec2.DescribeInstanceTypeOfferingsOutput{
				InstanceTypeOfferings: []types.InstanceTypeOffering{
					{InstanceType: types.InstanceTypeT3Medium},
				},
			}, nil
		},
	}

	m := &Manager{
		ec2Client: mockClient,
		config:    &config.Config{},
	}

	spec := &LaunchSpec{
		InstanceTypes: []string{"c8g.xlarge", "m8g.large"},
		SubnetID:      "subnet-123",
		Arch:          "arm64",
	}

	_, err := m.buildLaunchTemplateConfigs(context.Background(), spec)
	if err == nil {
		t.Error("expected error when all instance types are unavailable")
	}
	if !strings.Contains(err.Error(), "no instance types available") {
		t.Errorf("expected 'no instance types available' error, got: %v", err)
	}
}

func TestCreateOnDemandInstance(t *testing.T) {
	t.Run("Creates on-demand instance", func(t *testing.T) {
		spec := &LaunchSpec{RunID: 12345, InstanceType: "t4g.medium", SubnetID: "subnet-1", Pool: "default", Arch: "arm64"}
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				if params.InstanceMarketOptions != nil {
					t.Error("InstanceMarketOptions should be nil for on-demand")
				}
				if params.InstanceType != types.InstanceType(spec.InstanceType) {
					t.Errorf("InstanceType = %v, want %v", params.InstanceType, spec.InstanceType)
				}
				if aws.ToString(params.SubnetId) != spec.SubnetID {
					t.Errorf("SubnetId = %v, want %v", aws.ToString(params.SubnetId), spec.SubnetID)
				}
				if aws.ToInt32(params.MinCount) != 1 || aws.ToInt32(params.MaxCount) != 1 {
					t.Errorf("MinCount/MaxCount should be 1")
				}
				if len(params.TagSpecifications) != 1 {
					t.Fatalf("TagSpecifications should have 1 entry (instance only), got %d", len(params.TagSpecifications))
				}
				if params.TagSpecifications[0].ResourceType != types.ResourceTypeInstance {
					t.Errorf("TagSpecification resource type = %v, want instance", params.TagSpecifications[0].ResourceType)
				}
				return &ec2.RunInstancesOutput{
					Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
				}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		instanceID, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if instanceID != testInstanceID {
			t.Errorf("instanceID = %q, want %q", instanceID, testInstanceID)
		}
	})

	t.Run("Creates on-demand instance with storage", func(t *testing.T) {
		spec := &LaunchSpec{RunID: 12345, InstanceType: "c7g.xlarge", SubnetID: "subnet-1", Pool: "default", Arch: "arm64", StorageGiB: 100, ThroughputMiBps: 250}
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				if len(params.BlockDeviceMappings) == 0 {
					t.Error("BlockDeviceMappings should not be empty when StorageGiB > 0")
				} else {
					bdm := params.BlockDeviceMappings[0]
					if aws.ToInt32(bdm.Ebs.Throughput) != 250 {
						t.Errorf("Throughput = %d, want 250", aws.ToInt32(bdm.Ebs.Throughput))
					}
					if aws.ToInt32(bdm.Ebs.VolumeSize) != 100 {
						t.Errorf("VolumeSize = %d, want 100", aws.ToInt32(bdm.Ebs.VolumeSize))
					}
					if !aws.ToBool(bdm.Ebs.Encrypted) {
						t.Error("EBS volume should be encrypted")
					}
					if bdm.Ebs.VolumeType != types.VolumeTypeGp3 {
						t.Errorf("VolumeType = %v, want gp3", bdm.Ebs.VolumeType)
					}
				}
				return &ec2.RunInstancesOutput{
					Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
				}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("Returns error for unknown architecture", func(t *testing.T) {
		spec := &LaunchSpec{RunID: 12345, InstanceType: "x99.mystery", SubnetID: "subnet-1", Pool: "default"}
		manager := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "cannot determine architecture") {
			t.Errorf("error = %q, want error containing 'cannot determine architecture'", err)
		}
	})

	t.Run("Returns error on API failure", func(t *testing.T) {
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, _ *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				return nil, errors.New("API error")
			},
		}
		spec := &LaunchSpec{RunID: 12345, InstanceType: "t4g.medium", SubnetID: "subnet-1", Pool: "default", Arch: "arm64"}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "failed to run instance") {
			t.Errorf("error = %q, want error containing 'failed to run instance'", err)
		}
	})

	t.Run("Returns error when no instances created", func(t *testing.T) {
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, _ *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				return &ec2.RunInstancesOutput{Instances: []types.Instance{}}, nil
			},
		}
		spec := &LaunchSpec{RunID: 12345, InstanceType: "t4g.medium", SubnetID: "subnet-1", Pool: "default", Arch: "arm64"}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "no instance created") {
			t.Errorf("error = %q, want error containing 'no instance created'", err)
		}
	})
}

func TestCreateOnDemandInstance_AZFallback(t *testing.T) {
	t.Run("Advances to next subnet on capacity exhaustion", func(t *testing.T) {
		spec := &LaunchSpec{
			RunID:        12345,
			InstanceType: "c8g.xlarge",
			SubnetID:     "subnet-1",
			SubnetIDs:    []string{"subnet-1", "subnet-2"},
			Pool:         "default",
			Arch:         "arm64",
		}
		var attemptedSubnets []string
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				subnet := aws.ToString(params.SubnetId)
				attemptedSubnets = append(attemptedSubnets, subnet)
				if subnet == "subnet-1" {
					return nil, &mockAPIError{code: "InsufficientInstanceCapacity", message: "insufficient capacity"}
				}
				return &ec2.RunInstancesOutput{
					Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
				}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		instanceID, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if instanceID != testInstanceID {
			t.Errorf("instanceID = %q, want %q", instanceID, testInstanceID)
		}
		if len(attemptedSubnets) != 2 {
			t.Fatalf("expected 2 RunInstances attempts, got %d (%v)", len(attemptedSubnets), attemptedSubnets)
		}
		if attemptedSubnets[0] != "subnet-1" || attemptedSubnets[1] != "subnet-2" {
			t.Errorf("attempted subnets = %v, want [subnet-1 subnet-2]", attemptedSubnets)
		}
	})

	t.Run("Returns last error when all subnets exhausted", func(t *testing.T) {
		spec := &LaunchSpec{
			RunID:        12345,
			InstanceType: "c8g.xlarge",
			SubnetID:     "subnet-1",
			SubnetIDs:    []string{"subnet-1", "subnet-2", "subnet-3"},
			Pool:         "default",
			Arch:         "arm64",
		}
		var attemptedSubnets []string
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				subnet := aws.ToString(params.SubnetId)
				attemptedSubnets = append(attemptedSubnets, subnet)
				return nil, &mockAPIError{code: "InsufficientInstanceCapacity", message: "no capacity in " + subnet}
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err == nil {
			t.Fatal("expected error when all subnets exhausted, got nil")
		}
		if len(attemptedSubnets) != 3 {
			t.Errorf("expected all 3 subnets attempted, got %d (%v)", len(attemptedSubnets), attemptedSubnets)
		}
		if !strings.Contains(err.Error(), "subnet-3") {
			t.Errorf("error = %q, want last subnet (subnet-3) error surfaced", err)
		}
	})

	t.Run("Fails fast on non-capacity error without rotating", func(t *testing.T) {
		spec := &LaunchSpec{
			RunID:        12345,
			InstanceType: "c8g.xlarge",
			SubnetID:     "subnet-1",
			SubnetIDs:    []string{"subnet-1", "subnet-2"},
			Pool:         "default",
			Arch:         "arm64",
		}
		var attemptedSubnets []string
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				attemptedSubnets = append(attemptedSubnets, aws.ToString(params.SubnetId))
				return nil, &mockAPIError{code: "UnauthorizedOperation", message: "not authorized"}
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err == nil {
			t.Fatal("expected error on non-capacity failure, got nil")
		}
		if len(attemptedSubnets) != 1 {
			t.Errorf("expected exactly 1 attempt (no rotation), got %d (%v)", len(attemptedSubnets), attemptedSubnets)
		}
	})

	t.Run("Empty SubnetIDs falls back to single SubnetID", func(t *testing.T) {
		spec := &LaunchSpec{
			RunID:        12345,
			InstanceType: "t4g.medium",
			SubnetID:     "subnet-only",
			Pool:         "default",
			Arch:         "arm64",
		}
		var attemptedSubnets []string
		mock := &mockEC2Client{
			RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				attemptedSubnets = append(attemptedSubnets, aws.ToString(params.SubnetId))
				return &ec2.RunInstancesOutput{
					Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
				}, nil
			},
		}
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

		instanceID, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if instanceID != testInstanceID {
			t.Errorf("instanceID = %q, want %q", instanceID, testInstanceID)
		}
		if len(attemptedSubnets) != 1 || attemptedSubnets[0] != "subnet-only" {
			t.Errorf("attempted subnets = %v, want [subnet-only]", attemptedSubnets)
		}
	})
}

func TestIsCapacityError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{
			name: "InsufficientInstanceCapacity APIError",
			err:  &mockAPIError{code: "InsufficientInstanceCapacity", message: "We currently do not have sufficient capacity"},
			want: true,
		},
		{
			name: "Unsupported APIError (type not available in AZ)",
			err:  &mockAPIError{code: "Unsupported", message: "instance type not supported in this AZ"},
			want: true,
		},
		{
			name: "InsufficientCapacity APIError",
			err:  &mockAPIError{code: "InsufficientCapacity", message: "no capacity"},
			want: true,
		},
		{
			name: "substring fallback on plain error",
			err:  errors.New("RunInstances failed: insufficient capacity in az-1"),
			want: true,
		},
		{
			name: "wrapped APIError",
			err:  fmt.Errorf("run instance: %w", &mockAPIError{code: "InsufficientInstanceCapacity", message: "x"}),
			want: true,
		},
		{
			name: "unrelated APIError",
			err:  &mockAPIError{code: "UnauthorizedOperation", message: "not authorized"},
			want: false,
		},
		{
			name: "unrelated plain error",
			err:  errors.New("bad config"),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCapacityError(tt.err); got != tt.want {
				t.Errorf("isCapacityError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestCreateOnDemandInstance_ArchAutoDetection(t *testing.T) {
	var capturedParams *ec2.RunInstancesInput

	mock := &mockEC2Client{
		RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			capturedParams = params
			return &ec2.RunInstancesOutput{
				Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
			}, nil
		},
	}

	t.Run("Auto-detects arm64 from instance type", func(t *testing.T) {
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1"}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := aws.ToString(capturedParams.LaunchTemplate.LaunchTemplateName); got != "runs-fleet-runner-arm64" {
			t.Errorf("LaunchTemplateName = %q, want runs-fleet-runner-arm64", got)
		}
	})

	t.Run("Auto-detects amd64 from instance type", func(t *testing.T) {
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}
		spec := &LaunchSpec{RunID: 1, InstanceType: "c6i.large", SubnetID: "subnet-1"}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := aws.ToString(capturedParams.LaunchTemplate.LaunchTemplateName); got != "runs-fleet-runner-amd64" {
			t.Errorf("LaunchTemplateName = %q, want runs-fleet-runner-amd64", got)
		}
	})

	t.Run("Explicit arch overrides auto-detection", func(t *testing.T) {
		manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}
		spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Arch: "amd64"}

		_, err := manager.CreateOnDemandInstance(context.Background(), spec)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := aws.ToString(capturedParams.LaunchTemplate.LaunchTemplateName); got != "runs-fleet-runner-amd64" {
			t.Errorf("LaunchTemplateName = %q, want runs-fleet-runner-amd64 (explicit override)", got)
		}
	})
}

func TestCreateOnDemandInstance_ContextCancellation(t *testing.T) {
	mock := &mockEC2Client{
		RunInstancesFunc: func(ctx context.Context, _ *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			return nil, ctx.Err()
		},
	}

	manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}
	spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Arch: "arm64"}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := manager.CreateOnDemandInstance(ctx, spec)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if !strings.Contains(err.Error(), "failed to run instance") {
		t.Errorf("error = %q, want error containing 'failed to run instance'", err)
	}
}

func TestCreateOnDemandInstance_StorageBoundaries(t *testing.T) {
	tests := []struct {
		name       string
		storageGiB int
		wantBDM    bool
	}{
		{"Zero storage uses template default", 0, false},
		{"Minimum 1 GiB", 1, true},
		{"Maximum 16384 GiB", 16384, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedParams *ec2.RunInstancesInput
			mock := &mockEC2Client{
				RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
					capturedParams = params
					return &ec2.RunInstancesOutput{
						Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
					}, nil
				},
			}

			manager := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}
			spec := &LaunchSpec{RunID: 1, InstanceType: "t4g.medium", SubnetID: "subnet-1", Arch: "arm64", StorageGiB: tt.storageGiB}

			_, err := manager.CreateOnDemandInstance(context.Background(), spec)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			hasBDM := len(capturedParams.BlockDeviceMappings) > 0
			if hasBDM != tt.wantBDM {
				t.Errorf("BlockDeviceMappings present = %v, want %v", hasBDM, tt.wantBDM)
			}
			if tt.wantBDM {
				bdm := capturedParams.BlockDeviceMappings[0]
				if aws.ToInt32(bdm.Ebs.VolumeSize) != int32(tt.storageGiB) {
					t.Errorf("VolumeSize = %d, want %d", aws.ToInt32(bdm.Ebs.VolumeSize), tt.storageGiB)
				}
				if !aws.ToBool(bdm.Ebs.Encrypted) {
					t.Error("EBS volume should be encrypted")
				}
				if !aws.ToBool(bdm.Ebs.DeleteOnTermination) {
					t.Error("EBS volume should be set to delete on termination")
				}
				if bdm.Ebs.VolumeType != types.VolumeTypeGp3 {
					t.Errorf("VolumeType = %v, want gp3", bdm.Ebs.VolumeType)
				}
			}
		})
	}
}

func TestCreateOnDemandInstance_Tags(t *testing.T) {
	var capturedTags []types.TagSpecification

	mock := &mockEC2Client{
		RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			capturedTags = params.TagSpecifications
			return &ec2.RunInstancesOutput{
				Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}},
			}, nil
		},
	}

	manager := &Manager{
		ec2Client: mock,
		config: &config.Config{
			LaunchTemplateName: "runs-fleet-runner",
			RunnerImage:        "ghcr.io/org/runner:latest",
		},
	}

	spec := &LaunchSpec{
		RunID:        12345,
		InstanceType: "t4g.medium",
		SubnetID:     "subnet-1",
		Pool:         "test-pool",
		Arch:         "arm64",
		Repo:         "my-repo",
	}

	_, err := manager.CreateOnDemandInstance(context.Background(), spec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(capturedTags) != 1 {
		t.Fatalf("TagSpecifications should have 1 entry (instance only), got %d", len(capturedTags))
	}
	if capturedTags[0].ResourceType != types.ResourceTypeInstance {
		t.Errorf("ResourceType = %v, want instance", capturedTags[0].ResourceType)
	}

	tagMap := make(map[string]string)
	for _, tag := range capturedTags[0].Tags {
		tagMap[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}

	expectedTags := map[string]string{
		"runs-fleet:run-id":  "12345",
		"runs-fleet:managed": "true",
		"runs-fleet:pool":    "test-pool",
		"runs-fleet:arch":    "arm64",
		"Role":               "my-repo",
	}

	for key, wantValue := range expectedTags {
		if gotValue, exists := tagMap[key]; !exists {
			t.Errorf("tag %q not found", key)
		} else if gotValue != wantValue {
			t.Errorf("tag %q = %q, want %q", key, gotValue, wantValue)
		}
	}
}

func TestRankInstanceTypesByPrice(t *testing.T) {
	tests := []struct {
		name          string
		instanceTypes []string
		prices        map[string]float64
		want          []string
	}{
		{
			name:          "weighted interleave cheapest first",
			instanceTypes: []string{"c7g.xlarge", "m7g.xlarge", "t4g.xlarge"},
			prices: map[string]float64{
				"c7g.xlarge": 0.0435,
				"m7g.xlarge": 0.0520,
				"t4g.xlarge": 0.0202,
			},
			// t4g: round(0.052/0.0202)=3, c7g: round(0.052/0.0435)=1, m7g: 1
			want: []string{"t4g.xlarge", "c7g.xlarge", "m7g.xlarge", "t4g.xlarge", "t4g.xlarge"},
		},
		{
			name:          "no prices preserves order",
			instanceTypes: []string{"c7g.xlarge", "m7g.xlarge"},
			prices:        nil,
			want:          []string{"c7g.xlarge", "m7g.xlarge"},
		},
		{
			name:          "single type returns it",
			instanceTypes: []string{"t4g.medium"},
			prices:        map[string]float64{"t4g.medium": 0.01},
			want:          []string{"t4g.medium"},
		},
		{
			name:          "unpriced types get weight 1",
			instanceTypes: []string{"c7g.xlarge", "unknown.type", "t4g.xlarge"},
			prices: map[string]float64{
				"c7g.xlarge": 0.0435,
				"t4g.xlarge": 0.0202,
			},
			// t4g: round(0.0435/0.0202)=2, c7g: 1, unknown: 1
			want: []string{"t4g.xlarge", "c7g.xlarge", "unknown.type", "t4g.xlarge"},
		},
		{
			name:          "equal prices equal weights",
			instanceTypes: []string{"a.large", "b.large"},
			prices: map[string]float64{
				"a.large": 0.05,
				"b.large": 0.05,
			},
			want: []string{"a.large", "b.large"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := &Manager{
				ec2Client: &mockEC2Client{},
				config:    &config.Config{},
			}

			if tt.prices != nil {
				mgr.spotCache.mu.Lock()
				mgr.spotCache.prices = tt.prices
				mgr.spotCache.expires = time.Now().Add(5 * time.Minute)
				mgr.spotCache.mu.Unlock()
			}

			got := mgr.RankInstanceTypesByPrice(context.Background(), tt.instanceTypes)
			if len(got) != len(tt.want) {
				t.Fatalf("RankInstanceTypesByPrice() returned %d types, want %d: got %v", len(got), len(tt.want), got)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("index %d: got %q, want %q (full: %v)", i, got[i], tt.want[i], got)
				}
			}
		})
	}
}

// collectOverrideSubnets returns the set of subnet IDs referenced by the
// overrides across all launch template configs in the request.
func collectOverrideSubnets(req *ec2.CreateFleetInput) map[string]int {
	seen := make(map[string]int)
	for _, cfg := range req.LaunchTemplateConfigs {
		for _, o := range cfg.Overrides {
			seen[aws.ToString(o.SubnetId)]++
		}
	}
	return seen
}

// collectOverrideTypesPerSubnet maps each subnet to the set of instance types
// placed in it across all configs.
func collectOverrideTypesPerSubnet(req *ec2.CreateFleetInput) map[string]map[string]bool {
	m := make(map[string]map[string]bool)
	for _, cfg := range req.LaunchTemplateConfigs {
		for _, o := range cfg.Overrides {
			subnet := aws.ToString(o.SubnetId)
			if m[subnet] == nil {
				m[subnet] = make(map[string]bool)
			}
			m[subnet][string(o.InstanceType)] = true
		}
	}
	return m
}

func TestBuildLaunchTemplateConfigs_SpansAllSubnets(t *testing.T) {
	m := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{}}

	subnets := []string{"subnet-1a", "subnet-1c", "subnet-1d"}
	spec := &LaunchSpec{
		Arch:          "arm64",
		InstanceTypes: []string{"c7g.xlarge", "c7g.2xlarge", "m7g.xlarge", "t4g.medium"},
		SubnetIDs:     subnets,
		SubnetID:      subnets[0],
	}

	req, err := m.buildFleetRequest(context.Background(), spec, true, nil)
	if err != nil {
		t.Fatalf("buildFleetRequest() error = %v", err)
	}

	gotSubnets := collectOverrideSubnets(req)
	for _, s := range subnets {
		if gotSubnets[s] == 0 {
			t.Errorf("subnet %q has no overrides; want every configured subnet represented (got %v)", s, gotSubnets)
		}
	}
}

func TestBuildLaunchTemplateConfigs_PreservesTypeDiversityAcrossSubnets(t *testing.T) {
	m := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{}}

	subnets := []string{"subnet-1a", "subnet-1c"}
	instTypes := []string{"c7g.xlarge", "c7g.2xlarge", "m7g.xlarge"}
	spec := &LaunchSpec{
		Arch:          "arm64",
		InstanceTypes: instTypes,
		SubnetIDs:     subnets,
		SubnetID:      subnets[0],
	}

	req, err := m.buildFleetRequest(context.Background(), spec, true, nil)
	if err != nil {
		t.Fatalf("buildFleetRequest() error = %v", err)
	}

	perSubnet := collectOverrideTypesPerSubnet(req)
	for _, s := range subnets {
		if len(perSubnet[s]) < 2 {
			t.Errorf("subnet %q has only %d instance types; want diversity preserved (got %v)", s, len(perSubnet[s]), perSubnet[s])
		}
	}
}

func TestBuildLaunchTemplateConfigs_MultiSubnetNotConfinedToOneAZ(t *testing.T) {
	// Regression: pre-fix behavior pinned all overrides to a single subnet.
	m := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{}}

	subnets := []string{"subnet-1a", "subnet-1c", "subnet-1d"}
	spec := &LaunchSpec{
		Arch:          "arm64",
		InstanceTypes: []string{"c7g.xlarge", "c7g.2xlarge"},
		SubnetIDs:     subnets,
		SubnetID:      subnets[0],
	}

	req, err := m.buildFleetRequest(context.Background(), spec, true, nil)
	if err != nil {
		t.Fatalf("buildFleetRequest() error = %v", err)
	}

	gotSubnets := collectOverrideSubnets(req)
	if len(gotSubnets) < len(subnets) {
		t.Fatalf("overrides confined to %d subnet(s) %v; want all %d configured AZs represented", len(gotSubnets), gotSubnets, len(subnets))
	}
}

func TestBuildLaunchTemplateConfigs_RespectsOverrideCapAndCoversEveryAZ(t *testing.T) {
	// Many types across many subnets: the total override count must stay within
	// the cap, but AZ coverage takes priority over types-per-subnet.
	m := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{}}

	subnets := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		subnets = append(subnets, "subnet-"+string(rune('a'+i)))
	}
	instTypes := []string{
		"c7g.large", "c7g.xlarge", "c7g.2xlarge", "c7g.4xlarge",
		"m7g.large", "m7g.xlarge", "m7g.2xlarge",
		"t4g.medium", "t4g.large", "t4g.xlarge",
	}
	spec := &LaunchSpec{
		Arch:          "arm64",
		InstanceTypes: instTypes,
		SubnetIDs:     subnets,
		SubnetID:      subnets[0],
	}

	// Use a manager whose availability filter passes all the listed types.
	m.ec2Client = &mockEC2Client{
		DescribeInstanceTypeOfferingsFunc: func(_ context.Context, _ *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
			offerings := make([]types.InstanceTypeOffering, 0, len(spec.InstanceTypes))
			for _, it := range spec.InstanceTypes {
				offerings = append(offerings, types.InstanceTypeOffering{InstanceType: types.InstanceType(it)})
			}
			return &ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: offerings}, nil
		},
	}

	configs, err := m.buildLaunchTemplateConfigs(context.Background(), spec)
	if err != nil {
		t.Fatalf("buildLaunchTemplateConfigs() error = %v", err)
	}

	total := 0
	gotSubnets := make(map[string]bool)
	for _, cfg := range configs {
		total += len(cfg.Overrides)
		for _, o := range cfg.Overrides {
			gotSubnets[aws.ToString(o.SubnetId)] = true
		}
	}

	if total > maxFleetOverrides {
		t.Errorf("total overrides = %d, want <= cap %d", total, maxFleetOverrides)
	}
	for _, s := range subnets {
		if !gotSubnets[s] {
			t.Errorf("subnet %q dropped; every AZ must be represented even under the cap (got %v)", s, gotSubnets)
		}
	}
}

func TestBuildLaunchTemplateConfigs_SingleSubnetFallbackUnchanged(t *testing.T) {
	// When SubnetIDs is empty, the legacy single-SubnetID behavior must hold:
	// every override pinned to spec.SubnetID.
	m := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{}}

	spec := &LaunchSpec{
		Arch:          "arm64",
		InstanceTypes: []string{"c7g.xlarge", "t4g.medium"},
		SubnetID:      "subnet-only",
	}

	configs, err := m.buildLaunchTemplateConfigs(context.Background(), spec)
	if err != nil {
		t.Fatalf("buildLaunchTemplateConfigs() error = %v", err)
	}

	for _, cfg := range configs {
		for _, o := range cfg.Overrides {
			if aws.ToString(o.SubnetId) != "subnet-only" {
				t.Errorf("override subnet = %q, want %q (single-subnet fallback)", aws.ToString(o.SubnetId), "subnet-only")
			}
		}
	}
}

func TestConfigureOnDemandRequest_MultiSubnet(t *testing.T) {
	m := &Manager{ec2Client: &mockEC2Client{}, config: &config.Config{}}

	subnets := []string{"subnet-1a", "subnet-1c", "subnet-1d"}
	spec := &LaunchSpec{
		Arch:         "arm64",
		InstanceType: "c7g.xlarge",
		SubnetIDs:    subnets,
		SubnetID:     subnets[0],
	}

	req, err := m.buildFleetRequest(context.Background(), spec, false, nil)
	if err != nil {
		t.Fatalf("buildFleetRequest() error = %v", err)
	}

	gotSubnets := collectOverrideSubnets(req)
	for _, s := range subnets {
		if gotSubnets[s] == 0 {
			t.Errorf("on-demand subnet %q has no override; want every configured subnet represented (got %v)", s, gotSubnets)
		}
	}
}

// prodSubnetAZTopology mirrors the deployment that triggered InvalidFleetConfig:
// 6 subnets across only 3 AZs (2 subnets per AZ).
var prodSubnetAZTopology = map[string]string{
	"subnet-99ade5d0":          "ap-northeast-1a",
	"subnet-05686e9cb53980a93": "ap-northeast-1a",
	"subnet-ce901495":          "ap-northeast-1c",
	"subnet-0c8bdeba7584c6c53": "ap-northeast-1c",
	"subnet-fe0827d6":          "ap-northeast-1d",
	"subnet-090998be165241ea9": "ap-northeast-1d",
}

func subnetAZMock(topology map[string]string, calls *int) *mockEC2Client {
	return &mockEC2Client{
		DescribeSubnetsFunc: func(_ context.Context, params *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
			if calls != nil {
				*calls++
			}
			out := make([]types.Subnet, 0, len(params.SubnetIds))
			for _, id := range params.SubnetIds {
				az, ok := topology[id]
				if !ok {
					continue
				}
				out = append(out, types.Subnet{
					SubnetId:         aws.String(id),
					AvailabilityZone: aws.String(az),
				})
			}
			return &ec2.DescribeSubnetsOutput{Subnets: out}, nil
		},
	}
}

func TestSubnetsOnePerAZ_DeduplicatesByAZ(t *testing.T) {
	topology := map[string]string{
		"s1": "az-a",
		"s2": "az-a",
		"s3": "az-c",
		"s4": "az-d",
	}
	m := &Manager{ec2Client: subnetAZMock(topology, nil), config: &config.Config{}}

	got := m.subnetsOnePerAZ(context.Background(), []string{"s1", "s2", "s3", "s4"})

	// One subnet per AZ, first-seen wins, input order preserved.
	want := []string{"s1", "s3", "s4"}
	if len(got) != len(want) {
		t.Fatalf("subnetsOnePerAZ() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("subnetsOnePerAZ() = %v, want %v (order/selection mismatch)", got, want)
		}
	}
}

func TestSubnetsOnePerAZ_DescribeFailsFallsBackToRawList(t *testing.T) {
	m := &Manager{
		ec2Client: &mockEC2Client{
			DescribeSubnetsFunc: func(_ context.Context, _ *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
				return nil, errors.New("describe subnets boom")
			},
		},
		config: &config.Config{},
	}

	in := []string{"s1", "s2", "s3"}
	got := m.subnetsOnePerAZ(context.Background(), in)

	if len(got) != len(in) {
		t.Fatalf("on DescribeSubnets failure, subnetsOnePerAZ() = %v, want raw list %v", got, in)
	}
	for i := range in {
		if got[i] != in[i] {
			t.Fatalf("on DescribeSubnets failure, subnetsOnePerAZ() = %v, want raw list %v", got, in)
		}
	}
}

func TestSubnetsOnePerAZ_CachesAZResolution(t *testing.T) {
	calls := 0
	m := &Manager{ec2Client: subnetAZMock(prodSubnetAZTopology, &calls), config: &config.Config{}}

	subnets := []string{
		"subnet-99ade5d0", "subnet-05686e9cb53980a93",
		"subnet-ce901495", "subnet-0c8bdeba7584c6c53",
		"subnet-fe0827d6", "subnet-090998be165241ea9",
	}
	for i := 0; i < 5; i++ {
		_ = m.subnetsOnePerAZ(context.Background(), subnets)
	}

	if calls != 1 {
		t.Fatalf("DescribeSubnets called %d times across repeated resolution; want 1 (cached)", calls)
	}
}

func TestSubnetsOnePerAZ_EdgeCases(t *testing.T) {
	m := &Manager{ec2Client: subnetAZMock(prodSubnetAZTopology, nil), config: &config.Config{}}

	if got := m.subnetsOnePerAZ(context.Background(), nil); got != nil {
		t.Errorf("nil subnets: got %v, want nil", got)
	}
	if got := m.subnetsOnePerAZ(context.Background(), []string{}); len(got) != 0 {
		t.Errorf("empty subnets: got %v, want empty", got)
	}
	single := []string{"subnet-99ade5d0"}
	if got := m.subnetsOnePerAZ(context.Background(), single); len(got) != 1 || got[0] != single[0] {
		t.Errorf("single subnet: got %v, want %v", got, single)
	}
}

// TestBuildFleetRequest_NoDuplicateTypeAZPools is the regression test for the
// production InvalidFleetConfig error: 6 subnets across 3 AZs must not yield two
// overrides sharing the same (instanceType, AZ) pool.
func TestBuildFleetRequest_NoDuplicateTypeAZPools(t *testing.T) {
	subnets := []string{
		"subnet-99ade5d0", "subnet-05686e9cb53980a93",
		"subnet-ce901495", "subnet-0c8bdeba7584c6c53",
		"subnet-fe0827d6", "subnet-090998be165241ea9",
	}

	for _, useSpot := range []bool{true, false} {
		t.Run(map[bool]string{true: "spot", false: "on_demand"}[useSpot], func(t *testing.T) {
			m := &Manager{ec2Client: subnetAZMock(prodSubnetAZTopology, nil), config: &config.Config{}}
			spec := &LaunchSpec{
				Arch:          "arm64",
				InstanceType:  "c7g.xlarge",
				InstanceTypes: []string{"c7g.xlarge", "c7g.2xlarge", "m7g.xlarge"},
				SubnetIDs:     subnets,
				SubnetID:      subnets[0],
			}

			req, err := m.buildFleetRequest(context.Background(), spec, useSpot, nil)
			if err != nil {
				t.Fatalf("buildFleetRequest() error = %v", err)
			}

			seen := make(map[string]string) // (type|AZ) -> subnet
			for _, cfg := range req.LaunchTemplateConfigs {
				for _, o := range cfg.Overrides {
					subnet := aws.ToString(o.SubnetId)
					az := prodSubnetAZTopology[subnet]
					key := string(o.InstanceType) + "|" + az
					if prev, dup := seen[key]; dup {
						t.Fatalf("duplicate instance pool (type=%s, az=%s) from subnets %q and %q; CreateFleet rejects this",
							o.InstanceType, az, prev, subnet)
					}
					seen[key] = subnet
				}
			}

			// Sanity: every AZ is still represented (one subnet per AZ).
			gotAZs := make(map[string]bool)
			for _, cfg := range req.LaunchTemplateConfigs {
				for _, o := range cfg.Overrides {
					gotAZs[prodSubnetAZTopology[aws.ToString(o.SubnetId)]] = true
				}
			}
			if len(gotAZs) != 3 {
				t.Errorf("overrides span %d AZs %v, want all 3 AZs represented", len(gotAZs), gotAZs)
			}
		})
	}
}

// TestCreateOnDemandInstance_DedupesSubnetsByAZ verifies the warm-pool RunInstances
// path does not iterate redundant same-AZ subnets.
func TestCreateOnDemandInstance_DedupesSubnetsByAZ(t *testing.T) {
	var triedSubnets []string
	mock := subnetAZMock(prodSubnetAZTopology, nil)
	mock.RunInstancesFunc = func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
		triedSubnets = append(triedSubnets, aws.ToString(params.SubnetId))
		return nil, &mockAPIError{code: "InsufficientInstanceCapacity", message: "no capacity"}
	}
	m := &Manager{ec2Client: mock, config: &config.Config{}}

	spec := &LaunchSpec{
		Arch:         "arm64",
		InstanceType: "c7g.xlarge",
		SubnetIDs: []string{
			"subnet-99ade5d0", "subnet-05686e9cb53980a93",
			"subnet-ce901495", "subnet-0c8bdeba7584c6c53",
			"subnet-fe0827d6", "subnet-090998be165241ea9",
		},
	}

	_, err := m.CreateOnDemandInstance(context.Background(), spec)
	if err == nil {
		t.Fatal("expected capacity error after exhausting all AZs")
	}

	if len(triedSubnets) != 3 {
		t.Fatalf("RunInstances tried %d subnets %v; want one per AZ (3)", len(triedSubnets), triedSubnets)
	}
	azSeen := make(map[string]bool)
	for _, s := range triedSubnets {
		az := prodSubnetAZTopology[s]
		if azSeen[az] {
			t.Fatalf("AZ %s retried with a second same-AZ subnet; subnets tried: %v", az, triedSubnets)
		}
		azSeen[az] = true
	}
}

func TestLaunchLearnsTypeAbsentFromSnapshot(t *testing.T) {
	swapCatalogForTest(t, newCatalog(seedCatalog))

	var lookups atomic.Int32
	var fleetInput *ec2.CreateFleetInput
	var runInput *ec2.RunInstancesInput
	mock := &mockEC2Client{
		DescribeInstanceTypesFunc: func(_ context.Context, params *ec2.DescribeInstanceTypesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
			lookups.Add(1)
			if !slices.Equal(params.InstanceTypes, []types.InstanceType{"t9g.medium"}) {
				t.Errorf("looked up %v, want [t9g.medium]", params.InstanceTypes)
			}
			return &ec2.DescribeInstanceTypesOutput{InstanceTypes: []types.InstanceTypeInfo{armInfo("t9g.medium", 2, 4)}}, nil
		},
		DescribeInstanceTypeOfferingsFunc: func(_ context.Context, _ *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
			return &ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: []types.InstanceTypeOffering{{InstanceType: "t9g.medium"}}}, nil
		},
		CreateFleetFunc: func(_ context.Context, params *ec2.CreateFleetInput, _ ...func(*ec2.Options)) (*ec2.CreateFleetOutput, error) {
			fleetInput = params
			return &ec2.CreateFleetOutput{Instances: []types.CreateFleetInstance{{InstanceIds: []string{testInstanceID}}}}, nil
		},
		RunInstancesFunc: func(_ context.Context, params *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			runInput = params
			return &ec2.RunInstancesOutput{Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}}}, nil
		},
	}
	m := &Manager{ec2Client: mock, config: &config.Config{LaunchTemplateName: "runs-fleet-runner"}}

	if _, err := m.CreateFleet(context.Background(), &LaunchSpec{RunID: 1, InstanceType: "t9g.medium", InstanceTypes: []string{"t9g.medium"}, SubnetID: "subnet-1"}); err != nil {
		t.Fatalf("CreateFleet() error = %v", err)
	}
	if fleetInput == nil || len(fleetInput.LaunchTemplateConfigs) != 1 {
		t.Fatalf("CreateFleet input = %+v", fleetInput)
	}
	if got := aws.ToString(fleetInput.LaunchTemplateConfigs[0].LaunchTemplateSpecification.LaunchTemplateName); got != arm64Template {
		t.Errorf("launch template = %q, want runs-fleet-runner-arm64", got)
	}
	if got := lookups.Load(); got != 1 {
		t.Errorf("DescribeInstanceTypes calls = %d, want 1", got)
	}

	swapCatalogForTest(t, newCatalog(seedCatalog))
	if _, err := m.CreateOnDemandInstance(context.Background(), &LaunchSpec{RunID: 1, InstanceType: "t9g.medium", SubnetID: "subnet-1"}); err != nil {
		t.Fatalf("CreateOnDemandInstance() error = %v", err)
	}
	if got := aws.ToString(runInput.LaunchTemplate.LaunchTemplateName); got != arm64Template {
		t.Errorf("launch template = %q, want runs-fleet-runner-arm64", got)
	}
	if got := lookups.Load(); got != 2 {
		t.Errorf("DescribeInstanceTypes calls = %d, want 2", got)
	}
}

func TestFleetThroughput(t *testing.T) {
	for _, tt := range []struct {
		name        string
		spot        bool
		disk        int
		wantSize    int32
		wantReads   int
		wantVersion string
	}{
		{"template size", true, 0, 40, 1, "17"},
		{"on-demand template size", false, 0, 40, 1, "17"},
		{"explicit size", false, 150, 150, 0, "$Latest"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			templates := &mockLaunchTemplateAPI{byName: map[string]*types.LaunchTemplateVersion{
				arm64Template: {VersionNumber: aws.Int64(17), LaunchTemplateData: &types.ResponseLaunchTemplateData{
					BlockDeviceMappings: []types.LaunchTemplateBlockDeviceMapping{
						{DeviceName: aws.String("/dev/xvdb"), Ebs: &types.LaunchTemplateEbsBlockDevice{VolumeSize: aws.Int32(500)}},
						{DeviceName: aws.String("/dev/xvda"), Ebs: &types.LaunchTemplateEbsBlockDevice{VolumeSize: aws.Int32(40)}},
					},
				}},
			}}
			m := &Manager{ec2Client: &mockEC2Client{LaunchTemplateAPI: templates}, config: &config.Config{}}
			spec := &LaunchSpec{InstanceType: "c7g.xlarge", Arch: "arm64", SubnetIDs: []string{"subnet-a", "subnet-b"}, StorageGiB: tt.disk, ThroughputMiBps: 250}
			req, err := m.buildFleetRequest(context.Background(), spec, tt.spot, nil)
			if err != nil {
				t.Fatal(err)
			}
			if v := aws.ToString(req.LaunchTemplateConfigs[0].LaunchTemplateSpecification.Version); v != tt.wantVersion {
				t.Fatalf("launch template version = %s, want %s", v, tt.wantVersion)
			}
			overrides := req.LaunchTemplateConfigs[0].Overrides
			if len(overrides) != 2 || templates.callCount() != tt.wantReads {
				t.Fatalf("overrides=%d template reads=%d", len(overrides), templates.callCount())
			}
			for _, override := range overrides {
				mappings := override.BlockDeviceMappings
				if len(mappings) != 1 || aws.ToString(mappings[0].DeviceName) != "/dev/xvda" {
					t.Fatalf("unexpected mappings: %+v", mappings)
				}
				ebs := mappings[0].Ebs
				if ebs == nil || aws.ToInt32(ebs.Throughput) != 250 || aws.ToInt32(ebs.VolumeSize) != tt.wantSize || ebs.Iops != nil || ebs.VolumeType != types.VolumeTypeGp3 || !aws.ToBool(ebs.Encrypted) || !aws.ToBool(ebs.DeleteOnTermination) {
					t.Errorf("unexpected EBS override: %+v", ebs)
				}
			}
		})
	}
}

func TestThroughputTemplateLookupFailure(t *testing.T) {
	denied := errors.New("access denied")
	m := &Manager{ec2Client: &mockEC2Client{LaunchTemplateAPI: &mockLaunchTemplateAPI{err: denied}}, config: &config.Config{}}
	spec := &LaunchSpec{InstanceType: "c7g.xlarge", Arch: "arm64", ThroughputMiBps: 250}
	if _, err := m.buildFleetRequest(context.Background(), spec, false, nil); !errors.Is(err, denied) {
		t.Fatalf("expected template error, got %v", err)
	}
}

func TestThroughputRequiresTemplateVersion(t *testing.T) {
	templates := &mockLaunchTemplateAPI{byName: map[string]*types.LaunchTemplateVersion{
		arm64Template: {LaunchTemplateData: &types.ResponseLaunchTemplateData{}},
	}}
	m := &Manager{ec2Client: &mockEC2Client{LaunchTemplateAPI: templates}, config: &config.Config{}}
	spec := &LaunchSpec{InstanceType: "c7g.xlarge", Arch: "arm64", ThroughputMiBps: 250}
	if _, err := m.buildFleetRequest(context.Background(), spec, true, nil); err == nil {
		t.Fatal("expected an error for an unversioned launch template")
	}
}

func TestThroughputRunInstancesUsesInspectedVersion(t *testing.T) {
	templates := &mockLaunchTemplateAPI{byName: map[string]*types.LaunchTemplateVersion{
		arm64Template: {VersionNumber: aws.Int64(42), LaunchTemplateData: &types.ResponseLaunchTemplateData{
			BlockDeviceMappings: []types.LaunchTemplateBlockDeviceMapping{
				{DeviceName: aws.String("/dev/xvda"), Ebs: &types.LaunchTemplateEbsBlockDevice{VolumeSize: aws.Int32(60)}},
			},
		}},
	}}
	client := &mockEC2Client{
		LaunchTemplateAPI: templates,
		RunInstancesFunc: func(_ context.Context, in *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			if aws.ToString(in.LaunchTemplate.Version) != "42" || aws.ToInt32(in.BlockDeviceMappings[0].Ebs.VolumeSize) != 60 {
				t.Error("expected the inspected template version and its disk size")
			}
			return &ec2.RunInstancesOutput{Instances: []types.Instance{{InstanceId: aws.String(testInstanceID)}}}, nil
		},
	}
	m := &Manager{ec2Client: client, config: &config.Config{}}
	if _, err := m.CreateOnDemandInstance(context.Background(), &LaunchSpec{InstanceType: "c7g.xlarge", Arch: "arm64", ThroughputMiBps: 250}); err != nil {
		t.Fatal(err)
	}
}
