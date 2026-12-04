package db

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const usagePrefix = "__usage_hour:"
const usageHours = 192

// UsageSample records observed running jobs and EC2 capacity; Partial marks unknown instance shapes.
type UsageSample struct {
	At              time.Time `json:"at" dynamodbav:"at"`
	ActiveJobs      int       `json:"active_jobs" dynamodbav:"jobs"`
	AllocatedVCPU   int       `json:"allocated_vcpu" dynamodbav:"allocated"`
	ProvisionedVCPU int       `json:"provisioned_vcpu" dynamodbav:"provisioned"`
	Partial         bool      `json:"partial" dynamodbav:"partial"`
}

func usageHourKey(at time.Time) string {
	return usagePrefix + strconv.FormatInt(at.Unix()/3600%usageHours, 10)
}

// AddUsageSample replaces a minute in a bounded eight-day ring, rejecting writes to a newer hour.
func (c *Client) AddUsageSample(ctx context.Context, sample UsageSample) error {
	if c.poolsTable == "" {
		return fmt.Errorf("pools table not configured")
	}
	key := map[string]types.AttributeValue{"pool_name": &types.AttributeValueMemberS{Value: usageHourKey(sample.At)}}
	hour := &types.AttributeValueMemberN{Value: strconv.FormatInt(sample.At.Unix()/3600, 10)}
	value, err := attributevalue.Marshal(sample)
	if err != nil {
		return fmt.Errorf("marshal usage sample: %w", err)
	}
	minute := "m" + sample.At.UTC().Format("04")
	update := &dynamodb.UpdateItemInput{TableName: aws.String(c.poolsTable), Key: key,
		UpdateExpression: aws.String("SET #minute = :sample"), ConditionExpression: aws.String("#hour = :hour"),
		ExpressionAttributeNames:  map[string]string{"#minute": minute, "#hour": "hour"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":sample": value, ":hour": hour},
	}
	if _, err = c.dynamoClient.UpdateItem(ctx, update); err == nil {
		return nil
	}
	var condition *types.ConditionalCheckFailedException
	if !errors.As(err, &condition) {
		return fmt.Errorf("record usage sample: %w", err)
	}
	_, err = c.dynamoClient.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(c.poolsTable),
		Item:                     map[string]types.AttributeValue{"pool_name": key["pool_name"], "hour": hour, minute: value},
		ConditionExpression:      aws.String("attribute_not_exists(#hour) OR #hour < :hour"),
		ExpressionAttributeNames: map[string]string{"#hour": "hour"}, ExpressionAttributeValues: map[string]types.AttributeValue{":hour": hour},
	})
	if errors.As(err, &condition) {
		_, err = c.dynamoClient.UpdateItem(ctx, update)
	}
	if err != nil {
		return fmt.Errorf("initialize usage hour: %w", err)
	}
	return nil
}

// GetUsageSamples returns ordered observations in an inclusive range of at most seven days; gaps remain absent.
func (c *Client) GetUsageSamples(ctx context.Context, from, until time.Time) ([]UsageSample, error) {
	if c.poolsTable == "" {
		return nil, fmt.Errorf("pools table not configured")
	}
	if until.Before(from) || until.Sub(from) > 7*24*time.Hour {
		return nil, fmt.Errorf("usage range must be within seven days")
	}
	hours := make(chan time.Time, 169)
	for at := from.UTC().Truncate(time.Hour); !at.After(until); at = at.Add(time.Hour) {
		hours <- at
	}
	close(hours)
	var mu sync.Mutex
	var points []UsageSample
	var readErr error
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for hour := range hours {
				output, err := c.dynamoClient.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(c.poolsTable), Key: map[string]types.AttributeValue{"pool_name": &types.AttributeValueMemberS{Value: usageHourKey(hour)}}})
				mu.Lock()
				if err != nil {
					readErr = errors.Join(readErr, err)
					mu.Unlock()
					continue
				}
				stored, ok := output.Item["hour"].(*types.AttributeValueMemberN)
				if !ok || stored.Value != strconv.FormatInt(hour.Unix()/3600, 10) {
					mu.Unlock()
					continue
				}
				for key, value := range output.Item {
					if !strings.HasPrefix(key, "m") {
						continue
					}
					var point UsageSample
					if err := attributevalue.Unmarshal(value, &point); err != nil {
						readErr = errors.Join(readErr, err)
						continue
					}
					if !point.At.Before(from) && !point.At.After(until) {
						points = append(points, point)
					}
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if readErr != nil {
		return nil, fmt.Errorf("read usage history: %w", readErr)
	}
	sort.Slice(points, func(i, j int) bool { return points[i].At.Before(points[j].At) })
	return points, nil
}
