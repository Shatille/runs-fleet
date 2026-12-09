package testbox

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// DynamoStore stores reservations by ID and indexes only active jobs.
type DynamoStore struct {
	Client *dynamodb.Client
	Table  string
}

// Get reads a strongly consistent reservation.
func (d DynamoStore) Get(ctx context.Context, id string) (Box, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &d.Table, ConsistentRead: aws.Bool(true), Key: map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: id}}})
	if err != nil {
		return Box{}, err
	}
	if len(out.Item) == 0 {
		return Box{}, ErrMissing
	}
	var b Box
	err = attributevalue.UnmarshalMap(out.Item, &b)
	return b, err
}

// Put creates at version zero or updates the exact version observed by the caller.
func (d DynamoStore) Put(ctx context.Context, b Box, previous int64) error {
	item, err := attributevalue.MarshalMap(b)
	if err != nil {
		return err
	}
	if b.State != Closed {
		item["active"] = &types.AttributeValueMemberS{Value: "yes"}
	}
	req := &dynamodb.PutItemInput{TableName: &d.Table, Item: item, ConditionExpression: aws.String("attribute_not_exists(id)")}
	if previous > 0 {
		value, e := attributevalue.Marshal(previous)
		if e != nil {
			return e
		}
		req.ConditionExpression = aws.String("#v = :v")
		req.ExpressionAttributeNames = map[string]string{"#v": "version"}
		req.ExpressionAttributeValues = map[string]types.AttributeValue{":v": value}
	}
	_, err = d.Client.PutItem(ctx, req)
	var conflict *types.ConditionalCheckFailedException
	if errors.As(err, &conflict) {
		return ErrConflict
	}
	return err
}

// Active walks all pages of the sparse active-boxes index.
func (d DynamoStore) Active(ctx context.Context, visit func(Box) error) error {
	pages := dynamodb.NewQueryPaginator(d.Client, &dynamodb.QueryInput{TableName: &d.Table, IndexName: aws.String("active-boxes"), KeyConditionExpression: aws.String("#a = :a"), ExpressionAttributeNames: map[string]string{"#a": "active"}, ExpressionAttributeValues: map[string]types.AttributeValue{":a": &types.AttributeValueMemberS{Value: "yes"}}})
	var failures error
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return errors.Join(failures, err)
		}
		for _, item := range page.Items {
			var b Box
			if err = attributevalue.UnmarshalMap(item, &b); err == nil {
				err = visit(b)
			}
			if err != nil {
				failures = errors.Join(failures, err)
			}
		}
	}
	return failures
}
