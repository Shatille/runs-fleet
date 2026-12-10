package testbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

func newMockDynamo(t *testing.T) DynamoStore {
	t.Helper()
	var mu sync.Mutex
	rows := map[string]map[string]map[string]any{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var p struct {
			Item, Key, ExpressionAttributeValues map[string]map[string]any
			IndexName                            string
		}
		if e := json.NewDecoder(r.Body).Decode(&p); e != nil {
			t.Error(e)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		switch strings.Split(r.Header.Get("X-Amz-Target"), ".")[1] {
		case "PutItem":
			key := p.Item["id"]["S"].(string)
			row := rows[key]
			if row != nil && row["version"]["N"] != p.ExpressionAttributeValues[":v"]["N"] {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"__type":"ConditionalCheckFailedException"}`))
				return
			}
			rows[key] = p.Item
		case "GetItem":
			_ = json.NewEncoder(w).Encode(map[string]any{"Item": rows[p.Key["id"]["S"].(string)]})
			return
		case "Query":
			if p.IndexName != "active-boxes" {
				t.Error("expected sparse index")
			}
			var items []any
			for _, row := range rows {
				if row["active"]["S"] == "yes" {
					items = append(items, row)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items})
			return
		default:
			t.Error("unexpected Dynamo API", r.Header.Get("X-Amz-Target"))
		}
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(s.Close)
	client := dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = &s.URL })
	return DynamoStore{Client: client, Table: "boxes"}
}

func TestDynamoReservationAndSparseIndex(t *testing.T) {
	d := newMockDynamo(t)
	ctx := context.Background()
	b := Box{ID: "box", Version: 1, State: Starting}
	if err := d.Put(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.Put(ctx, b, 0); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	n := 0
	visit := func(Box) error { n++; return nil }
	if err := d.Active(ctx, visit); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	b.State = Closed
	b.Version++
	if err := d.Put(ctx, b, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Active(ctx, visit); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
