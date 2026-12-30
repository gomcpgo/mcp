package async

import (
	"context"
	"sync"
	"time"
)

// OperationFunc is a long-running operation that can be executed asynchronously
type OperationFunc func(ctx context.Context) (interface{}, error)

// OperationStatus represents the current state of an operation
type OperationStatus string

const (
	StatusRunning   OperationStatus = "running"
	StatusCompleted OperationStatus = "completed"
	StatusFailed    OperationStatus = "failed"
)

// Operation represents a tracked async operation.
//
// Status, Result, Error and EndTime change while the operation runs: the
// goroutine of the operation, Cancel and the cleanup all set them. They are
// guarded by mu, so the package reads them with outcome and sets them with
// finish. The other fields do not change after the operation was created.
type Operation struct {
	ID         string
	Type       string
	Status     OperationStatus
	Result     interface{}
	Error      error
	StartTime  time.Time
	EndTime    time.Time
	CompleteCh chan struct{}
	cancelFunc context.CancelFunc // For cancelling the operation

	mu sync.Mutex
}

// finish records how the operation ended. The first outcome stays: an
// operation that was cancelled is not turned into a completed one when its
// function returns later. It reports whether this call set the outcome.
func (op *Operation) finish(status OperationStatus, result interface{}, err error) bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.Status != StatusRunning {
		return false
	}
	op.Status = status
	op.Result = result
	op.Error = err
	op.EndTime = timeNow().Now()
	return true
}

// outcome returns the fields that finish sets, read together.
func (op *Operation) outcome() (status OperationStatus, result interface{}, err error, endTime time.Time) {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.Status, op.Result, op.Error, op.EndTime
}

// ExecuteOptions configures how an operation should be executed
type ExecuteOptions struct {
	Type    string        // Operation type (e.g., "generate_image")
	Timeout time.Duration // How long to wait before returning "processing" status
}

// ExecutorConfig configures the operation executor
type ExecutorConfig struct {
	DefaultTimeout  time.Duration // Default timeout before returning "processing" (default: 15s)
	MaxLifetime     time.Duration // Maximum operation lifetime (default: 10m)
	RetentionPeriod time.Duration // How long to keep completed operations (default: 5m)
	CleanupInterval time.Duration // How often to clean up expired operations (default: 1m)
}

// DefaultConfig returns a default configuration
func DefaultConfig() ExecutorConfig {
	return ExecutorConfig{
		DefaultTimeout:  15 * time.Second,
		MaxLifetime:     10 * time.Minute,
		RetentionPeriod: 5 * time.Minute,
		CleanupInterval: 1 * time.Minute,
	}
}

// ExecuteResult is returned from Execute method
type ExecuteResult struct {
	Status        OperationStatus        `json:"status"`
	OperationID   string                 `json:"operation_id,omitempty"`
	OperationType string                 `json:"operation_type,omitempty"`
	Result        interface{}            `json:"result,omitempty"`
	Error         string                 `json:"error,omitempty"`
	Message       string                 `json:"message,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
}

// ContinueResult is returned from Continue method
type ContinueResult struct {
	Status        OperationStatus        `json:"status"`
	OperationID   string                 `json:"operation_id"`
	OperationType string                 `json:"operation_type"`
	Result        interface{}            `json:"result,omitempty"`
	Error         string                 `json:"error,omitempty"`
	Message       string                 `json:"message,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
}