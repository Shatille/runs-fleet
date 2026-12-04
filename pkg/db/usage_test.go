package db

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestUsageHistoryIgnoresOldRingSlotsAndBoundsSamples(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 30, 0, 0, time.UTC)
	point := UsageSample{At: now, ActiveJobs: 3, AllocatedVCPU: 12}
	value, _ := attributevalue.Marshal(point)
	c := &Client{poolsTable: "pools", dynamoClient: &MockDynamoDBAPI{GetItemFunc: func(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
		key := in.Key["pool_name"].(*types.AttributeValueMemberS).Value
		if !IsReservedPoolKey(key) {
			t.Errorf("unreserved usage key %s", key)
		}
		if key == usageHourKey(now) {
			return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"hour": &types.AttributeValueMemberN{Value: strconv.FormatInt(now.Unix()/3600, 10)}, "m30": value}}, nil
		}
		return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"hour": &types.AttributeValueMemberN{Value: "1"}, "m30": value}}, nil
	}}}
	points, err := c.GetUsageSamples(context.Background(), now.Add(-time.Hour), now)
	if err != nil || len(points) != 1 || points[0].ActiveJobs != 3 {
		t.Fatalf("points=%+v err=%v", points, err)
	}
}

func TestUsageWriterRotatesHourAndRetriesConcurrentInitialization(t *testing.T) {
	now := time.Now().UTC()
	updates, puts := 0, 0
	c := &Client{poolsTable: "pools", dynamoClient: &MockDynamoDBAPI{
		UpdateItemFunc: func(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
			updates++
			if in.ConditionExpression == nil || *in.ConditionExpression != "#hour = :hour" {
				t.Fatal("sample write must belong to its hour")
			}
			if updates == 1 {
				return nil, &types.ConditionalCheckFailedException{}
			}
			return &dynamodb.UpdateItemOutput{}, nil
		},
		PutItemFunc: func(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
			puts++
			if *in.ConditionExpression != "attribute_not_exists(#hour) OR #hour < :hour" {
				t.Fatal("stale sampler must not overwrite a newer hour")
			}
			return nil, &types.ConditionalCheckFailedException{}
		},
	}}
	if err := c.AddUsageSample(context.Background(), UsageSample{At: now, ActiveJobs: 2}); err != nil {
		t.Fatal(err)
	}
	if updates != 2 || puts != 1 {
		t.Fatalf("updates=%d puts=%d", updates, puts)
	}
	if usageHourKey(now) != usageHourKey(now.Add(192*time.Hour)) {
		t.Fatal("usage history storage is not bounded")
	}
}
