package testbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
)

// AWSOperations stages job-scoped requests and results in S3 and delivers tickets through SSM.
type AWSOperations struct {
	Objects          *s3.Client
	SSM              *ssm.Client
	Bucket, Document string
}

func objectKey(b Box, id, file string) string { return "testboxes/" + b.ID + "/" + id + "/" + file }
func awsCode(err error, code string) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == code
}

func (a AWSOperations) read(ctx context.Context, key string, limit int64) ([]byte, error) {
	out, err := a.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: &a.Bucket, Key: &key})
	if awsCode(err, "NoSuchKey") || awsCode(err, "NotFound") {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("oversized object")
	}
	return data, err
}

// Prepare persists immutable input before the orchestrator reserves the workspace.
func (a AWSOperations) Prepare(ctx context.Context, b Box, r testboxguest.Request) error {
	key := objectKey(b, r.ID, "request")
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = a.Objects.PutObject(ctx, &s3.PutObjectInput{Bucket: &a.Bucket, Key: &key, Body: bytes.NewReader(payload), IfNoneMatch: aws.String("*")})
	if awsCode(err, "PreconditionFailed") {
		previous, e := a.read(ctx, key, testboxguest.MaxRequest)
		if e != nil {
			return e
		}
		if !bytes.Equal(payload, previous) {
			return errors.New("operation ID already used with different input")
		}
		return nil
	}
	return err
}

// Deliver sends a staged operation if its previous command receipt is missing.
func (a AWSOperations) Deliver(ctx context.Context, b Box, id string) error {
	_, err := a.read(ctx, objectKey(b, id, "command"), 512)
	if !errors.Is(err, ErrMissing) {
		return err
	}
	return a.send(ctx, b, id)
}

func (a AWSOperations) send(ctx context.Context, b Box, id string) error {
	key := objectKey(b, id, "request")
	presign := s3.NewPresignClient(a.Objects, func(o *s3.PresignOptions) {
		o.Expires = 15 * time.Minute
		o.ClientOptions = append(o.ClientOptions, func(opts *s3.Options) { opts.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired })
	})
	in, err := presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &a.Bucket, Key: &key})
	if err != nil {
		return err
	}
	out, err := presign.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: &a.Bucket, Key: aws.String(objectKey(b, id, "result"))})
	if err != nil {
		return err
	}
	ticket, err := json.Marshal(map[string]string{"Box": b.ID, "Input": in.URL, "Output": out.URL})
	if err != nil {
		return err
	}
	sent, err := a.SSM.SendCommand(ctx, &ssm.SendCommandInput{DocumentName: &a.Document, InstanceIds: []string{b.Instance}, Parameters: map[string][]string{"ticket": {base64.RawURLEncoding.EncodeToString(ticket)}}, TimeoutSeconds: aws.Int32(60)})
	if err != nil {
		return err
	}
	if sent.Command == nil || sent.Command.CommandId == nil {
		return errors.New("SSM returned no command ID")
	}
	_, err = a.Objects.PutObject(ctx, &s3.PutObjectInput{Bucket: &a.Bucket, Key: aws.String(objectKey(b, id, "command")), Body: bytes.NewReader([]byte(*sent.Command.CommandId))})
	return err
}

// Result returns nil while delivery or execution is pending.
func (a AWSOperations) Result(ctx context.Context, b Box, id string) (*testboxguest.Result, error) {
	data, err := a.read(ctx, objectKey(b, id, "result"), 8*testboxguest.MaxOutput)
	if err == nil {
		var r testboxguest.Result
		err = json.Unmarshal(data, &r)
		return &r, err
	}
	if !errors.Is(err, ErrMissing) {
		return nil, err
	}
	if b.State == Closed {
		return nil, ErrMissing
	}
	command, err := a.read(ctx, objectKey(b, id, "command"), 512)
	if errors.Is(err, ErrMissing) {
		if b.ActiveOp == id && b.State == Ready {
			return nil, nil
		}
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	inv, err := a.SSM.GetCommandInvocation(ctx, &ssm.GetCommandInvocationInput{CommandId: aws.String(string(command)), InstanceId: &b.Instance})
	if awsCode(err, "InvocationDoesNotExist") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if inv.Status == types.CommandInvocationStatusFailed && inv.ResponseCode == testboxguest.RetryUpload && b.State == Ready && time.Since(time.Unix(b.Created, 0)) < Lifetime {
		return nil, a.send(ctx, b, id)
	}
	switch inv.Status {
	case types.CommandInvocationStatusCancelled, types.CommandInvocationStatusFailed, types.CommandInvocationStatusTimedOut:
		return &testboxguest.Result{Code: 1, Output: fmt.Sprintf("SSM delivery %s", inv.Status)}, nil
	}
	return nil, nil
}
