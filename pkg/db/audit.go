package db

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
)

// userTimestampIndexName is the GSI (hash: user, range: timestamp) the audit
// table is provisioned with -- required by schema, not optional like the
// jobs table's GSIs, so there is no setter to configure it.
const userTimestampIndexName = "user-index"

const auditTimestampAttr = "timestamp"

// auditRetention is how long an audit entry survives before DynamoDB TTL
// reaps it. 90 days matches the plan's compliance/ops-review window without
// keeping the table growing unbounded.
const auditRetention = 90 * 24 * time.Hour

// auditRecord represents an audit log entry stored in DynamoDB.
// Primary key is id (ULID, time-sortable); GSI user-index on (user, timestamp).
type auditRecord struct {
	ID        string         `dynamodbav:"id"`
	User      string         `dynamodbav:"user"`
	Action    string         `dynamodbav:"action"`
	Target    string         `dynamodbav:"target,omitempty"`
	Result    string         `dynamodbav:"result"`
	Details   map[string]any `dynamodbav:"details,omitempty"`
	ClientIP  string         `dynamodbav:"client_ip,omitempty"`
	Timestamp string         `dynamodbav:"timestamp"`
	TTL       int64          `dynamodbav:"ttl"`
}

// AuditEntry describes an admin action, either to record (ID/Timestamp
// ignored on write, generated internally) or as returned by ListAuditLogs.
type AuditEntry struct {
	ID        string
	User      string
	Action    string
	Target    string
	Result    string
	Details   map[string]any
	ClientIP  string
	Timestamp time.Time
}

// AuditFilter narrows ListAuditLogs results. Zero-value fields are unfiltered.
type AuditFilter struct {
	User   string
	Action string
	Since  time.Time
	Until  time.Time
	Limit  int
	Offset int
}

// RecordAudit persists an audit log entry. The id and timestamp are
// generated internally so callers never fabricate them.
func (c *Client) RecordAudit(ctx context.Context, entry AuditEntry) error {
	if c.auditTable == "" {
		return fmt.Errorf("audit table not configured")
	}

	user := entry.User
	if user == "" {
		user = "anonymous"
	}

	now := time.Now()
	record := auditRecord{
		ID:        ulid.Make().String(),
		User:      user,
		Action:    entry.Action,
		Target:    entry.Target,
		Result:    entry.Result,
		Details:   entry.Details,
		ClientIP:  entry.ClientIP,
		Timestamp: now.UTC().Format(time.RFC3339),
		TTL:       now.Add(auditRetention).Unix(),
	}

	item, err := attributevalue.MarshalMap(record)
	if err != nil {
		return fmt.Errorf("failed to marshal audit record: %w", err)
	}

	_, err = c.dynamoClient.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(c.auditTable),
		Item:      item,
	})
	if err != nil {
		return fmt.Errorf("failed to save audit record: %w", err)
	}

	return nil
}

// ListAuditLogs returns matching audit entries, newest first.
func (c *Client) ListAuditLogs(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	if c.auditTable == "" {
		return nil, fmt.Errorf("audit table not configured")
	}

	if filter.User != "" {
		entries, err := c.listAuditLogsViaGSI(ctx, filter)
		if err == nil {
			return entries, nil
		}
		if !isGSIValidationError(err) {
			return nil, err
		}
		dbLog.Warn(ctx, "GSI query failed, falling back to scan",
			"gsi", userTimestampIndexName,
			"error", err,
		)
	}

	return c.listAuditLogsViaScan(ctx, filter)
}

func (c *Client) listAuditLogsViaGSI(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	names := map[string]string{"#user": "user"}
	values := map[string]types.AttributeValue{
		":user": &types.AttributeValueMemberS{Value: filter.User},
	}
	keyCondition := "#user = :user"
	switch {
	case !filter.Since.IsZero() && !filter.Until.IsZero():
		keyCondition += " AND #timestamp BETWEEN :since AND :until"
	case !filter.Since.IsZero():
		keyCondition += " AND #timestamp >= :since"
	case !filter.Until.IsZero():
		keyCondition += " AND #timestamp <= :until"
	}
	if !filter.Since.IsZero() || !filter.Until.IsZero() {
		names["#timestamp"] = auditTimestampAttr
	}
	if !filter.Since.IsZero() {
		values[":since"] = &types.AttributeValueMemberS{Value: filter.Since.UTC().Format(time.RFC3339)}
	}
	if !filter.Until.IsZero() {
		values[":until"] = &types.AttributeValueMemberS{Value: filter.Until.UTC().Format(time.RFC3339)}
	}

	input := &dynamodb.QueryInput{
		TableName:              aws.String(c.auditTable),
		IndexName:              aws.String(userTimestampIndexName),
		KeyConditionExpression: aws.String(keyCondition),
	}
	if filter.Action != "" {
		input.FilterExpression = aws.String("#action = :action")
		names["#action"] = "action"
		values[":action"] = &types.AttributeValueMemberS{Value: filter.Action}
	}
	input.ExpressionAttributeNames = names
	input.ExpressionAttributeValues = values
	var entries []AuditEntry
	pages := dynamodb.NewQueryPaginator(c.dynamoClient, input)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to query GSI: %w", err)
		}
		entries = append(entries, parseAuditItems(page.Items)...)
	}
	return paginateAuditEntries(entries, filter), nil
}

func (c *Client) listAuditLogsViaScan(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	input := &dynamodb.ScanInput{
		TableName: aws.String(c.auditTable),
	}
	filterExpr, clauses := auditFilterClauses(filter)
	if filterExpr != "" {
		input.FilterExpression = aws.String(filterExpr)
		input.ExpressionAttributeNames = clauses.names
		input.ExpressionAttributeValues = clauses.values
	}

	var entries []AuditEntry
	var lastEvaluatedKey map[string]types.AttributeValue
	for {
		input.ExclusiveStartKey = lastEvaluatedKey

		output, err := c.dynamoClient.Scan(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("failed to scan audit logs: %w", err)
		}

		entries = append(entries, parseAuditItems(output.Items)...)

		lastEvaluatedKey = output.LastEvaluatedKey
		if lastEvaluatedKey == nil {
			break
		}
	}

	return paginateAuditEntries(entries, filter), nil
}

type auditExpressionAttrs struct {
	names  map[string]string
	values map[string]types.AttributeValue
}

func auditFilterClauses(filter AuditFilter) (string, auditExpressionAttrs) {
	attrs := auditExpressionAttrs{names: map[string]string{}, values: map[string]types.AttributeValue{}}
	var clauses []string

	if filter.User != "" {
		attrs.names["#user"] = "user"
		attrs.values[":user"] = &types.AttributeValueMemberS{Value: filter.User}
		clauses = append(clauses, "#user = :user")
	}
	if filter.Action != "" {
		attrs.names["#action"] = "action"
		attrs.values[":action"] = &types.AttributeValueMemberS{Value: filter.Action}
		clauses = append(clauses, "#action = :action")
	}
	if !filter.Since.IsZero() {
		attrs.names["#"+auditTimestampAttr] = auditTimestampAttr
		attrs.values[":since"] = &types.AttributeValueMemberS{Value: filter.Since.UTC().Format(time.RFC3339)}
		clauses = append(clauses, "#"+auditTimestampAttr+" >= :since")
	}
	if !filter.Until.IsZero() {
		attrs.names["#"+auditTimestampAttr] = auditTimestampAttr
		attrs.values[":until"] = &types.AttributeValueMemberS{Value: filter.Until.UTC().Format(time.RFC3339)}
		clauses = append(clauses, "#"+auditTimestampAttr+" <= :until")
	}

	if len(clauses) == 0 {
		return "", attrs
	}

	return strings.Join(clauses, " AND "), attrs
}

// paginateAuditEntries applies filter.Offset/Limit in memory. DynamoDB has
// no native offset; the audit table is expected to stay small enough
// (90-day TTL) that in-memory pagination over a filtered result set is fine.
func paginateAuditEntries(entries []AuditEntry, filter AuditFilter) []AuditEntry {
	slices.SortFunc(entries, func(a, b AuditEntry) int {
		if order := b.Timestamp.Compare(a.Timestamp); order != 0 {
			return order
		}
		return cmp.Compare(b.ID, a.ID)
	})
	if filter.Offset > 0 {
		if filter.Offset >= len(entries) {
			return nil
		}
		entries = entries[filter.Offset:]
	}
	if filter.Limit > 0 && filter.Limit < len(entries) {
		entries = entries[:filter.Limit]
	}
	return entries
}

func parseAuditItems(items []map[string]types.AttributeValue) []AuditEntry {
	var entries []AuditEntry
	for _, item := range items {
		var record auditRecord
		if err := attributevalue.UnmarshalMap(item, &record); err != nil {
			continue
		}
		entry := AuditEntry{
			ID:       record.ID,
			User:     record.User,
			Action:   record.Action,
			Target:   record.Target,
			Result:   record.Result,
			Details:  record.Details,
			ClientIP: record.ClientIP,
		}
		if record.Timestamp != "" {
			if t, err := time.Parse(time.RFC3339, record.Timestamp); err == nil {
				entry.Timestamp = t
			}
		}
		entries = append(entries, entry)
	}
	return entries
}
