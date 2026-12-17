// Package queue provides message queue abstractions for job orchestration.
package queue

import (
	"context"
	"time"
)

// Pinger is an optional interface for health checking queue connectivity.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Queue defines the interface for message queue operations.
// Implementations must provide FIFO semantics per message group.
type Queue interface {
	// SendMessage publishes a job message to the queue.
	// Returns error if the message cannot be sent.
	SendMessage(ctx context.Context, job *JobMessage) error

	// ReceiveMessages retrieves up to maxMessages with long polling.
	// waitTimeSeconds controls how long to wait for messages (0 = no wait).
	// Returns empty slice if no messages available.
	ReceiveMessages(ctx context.Context, maxMessages int32, waitTimeSeconds int32) ([]Message, error)

	// DeleteMessage acknowledges successful message processing.
	// handle is the SQS receipt handle.
	DeleteMessage(ctx context.Context, handle string) error
}

// Message represents a queue message in a provider-agnostic format.
type Message struct {
	// ID is the unique message identifier.
	ID string

	// Body contains the JSON-encoded JobMessage.
	Body string

	// Handle is the SQS ReceiptHandle used to delete/acknowledge the message.
	Handle string

	// Attributes contains message metadata (trace context, etc).
	Attributes map[string]string

	// SentAt is the time the message was enqueued, parsed from the SQS
	// SentTimestamp system attribute. It is the zero value when the attribute is
	// absent (e.g. non-SQS backends or older messages), in which case callers
	// must not compute a wait duration from it.
	SentAt time.Time
}

// JobMessage represents workflow job configuration for queue transport.
type JobMessage struct {
	JobID           int64    `json:"job_id,omitempty"`
	RunID           int64    `json:"run_id"`
	Repo            string   `json:"repo,omitempty"`
	InstanceType    string   `json:"instance_type"`
	Pool            string   `json:"pool,omitempty"`
	Spot            bool     `json:"spot"`
	OriginalLabel   string   `json:"original_label,omitempty"`
	RetryCount      int      `json:"retry_count,omitempty"`
	ForceOnDemand   bool     `json:"force_on_demand,omitempty"`
	Arch            string   `json:"arch,omitempty"` // amd64, arm64
	InstanceTypes   []string `json:"instance_types,omitempty"`
	ThroughputMiBps int      `json:"throughput_mibps,omitempty"`
	StorageGiB      int      `json:"storage_gib,omitempty"` // Disk storage in GiB
	Traceparent     string   `json:"traceparent,omitempty"`

	// Flexible instance spec for multi-spec pool matching
	CPUMin   int      `json:"cpu_min,omitempty"`
	CPUMax   int      `json:"cpu_max,omitempty"`
	RAMMin   float64  `json:"ram_min,omitempty"`
	RAMMax   float64  `json:"ram_max,omitempty"`
	Families []string `json:"families,omitempty"`
	Gen      int      `json:"gen,omitempty"`
}
