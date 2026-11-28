// Package cbws wraps the parts of the CBWS compute API the provider uses.
package cbws

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/google/uuid"
	computepb "go.cbws.cloud/api/compute/v1alpha1"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Compute is the part of the compute API the provider uses.
type Compute interface {
	ListMachineTypes(ctx context.Context) ([]*computepb.MachineType, error)
	// CreateMachine creates a machine and waits for the create operation.
	// md is sent as gRPC metadata, as key/value pairs.
	CreateMachine(ctx context.Context, project, id string, m *computepb.Machine, md map[string]string) (*computepb.Machine, error)
	GetMachine(ctx context.Context, name string) (*computepb.Machine, error)
	ListMachines(ctx context.Context, project string) ([]*computepb.Machine, error)
	// DeleteMachine starts the deletion of a machine and does not wait.
	DeleteMachine(ctx context.Context, name string) error
	// ResetMachine power cycles a machine. key makes repeated calls for one
	// reset idempotent.
	ResetMachine(ctx context.Context, name, key string) error
}

// NewCompute wraps an SDK client.
func NewCompute(c *computesdk.Client) Compute {
	return &compute{api: c.UnderlyingClient(), ops: c.Longrunning()}
}

type compute struct {
	api computepb.ComputeServiceClient
	ops longrunningpb.OperationsClient
}

func withKey(ctx context.Context, key string) context.Context {
	if key == "" {
		key = uuid.NewString()
	}
	return metadata.AppendToOutgoingContext(ctx, "Idempotency-Key", key)
}

func (c *compute) ListMachineTypes(ctx context.Context) ([]*computepb.MachineType, error) {
	var all []*computepb.MachineType
	token := ""
	for {
		resp, err := c.api.ListMachineTypes(ctx, &computepb.ListMachineTypesRequest{Parent: "zones/-", PageSize: 500, PageToken: token})
		if err != nil {
			return nil, err
		}
		all = append(all, resp.GetMachineTypes()...)
		if token = resp.GetNextPageToken(); token == "" {
			return all, nil
		}
	}
}

func (c *compute) CreateMachine(ctx context.Context, project, id string, m *computepb.Machine, md map[string]string) (*computepb.Machine, error) {
	callCtx := withKey(ctx, "")
	for k, v := range md {
		callCtx = metadata.AppendToOutgoingContext(callCtx, k, v)
	}
	op, err := c.api.CreateMachine(callCtx, &computepb.CreateMachineRequest{Parent: "projects/" + project, MachineId: id, Machine: m})
	if err != nil {
		return nil, err
	}
	if err := c.wait(ctx, op); err != nil {
		return nil, err
	}
	return c.GetMachine(ctx, "projects/"+project+"/machines/"+id)
}

func (c *compute) GetMachine(ctx context.Context, name string) (*computepb.Machine, error) {
	return c.api.GetMachine(ctx, &computepb.GetMachineRequest{Name: name})
}

func (c *compute) ListMachines(ctx context.Context, project string) ([]*computepb.Machine, error) {
	var all []*computepb.Machine
	token := ""
	for {
		resp, err := c.api.ListMachines(ctx, &computepb.ListMachinesRequest{Parent: "projects/" + project, PageSize: 500, PageToken: token})
		if err != nil {
			return nil, err
		}
		all = append(all, resp.GetMachines()...)
		if token = resp.GetNextPageToken(); token == "" {
			return all, nil
		}
	}
}

func (c *compute) DeleteMachine(ctx context.Context, name string) error {
	_, err := c.api.DeleteMachine(withKey(ctx, ""), &computepb.DeleteMachineRequest{Name: name})
	return err
}

func (c *compute) ResetMachine(ctx context.Context, name, key string) error {
	_, err := c.api.ResetMachine(withKey(ctx, key), &computepb.ResetMachineRequest{Name: name})
	return err
}

func (c *compute) wait(ctx context.Context, op *longrunningpb.Operation) error {
	for !op.GetDone() {
		next, err := c.ops.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{Name: op.GetName(), Timeout: durationpb.New(25 * time.Second)})
		if err != nil {
			if code := status.Code(err); (code == codes.DeadlineExceeded || code == codes.Unavailable) && ctx.Err() == nil {
				time.Sleep(time.Second)
				continue
			}
			return fmt.Errorf("waiting for %s: %w", op.GetName(), err)
		}
		op = next
	}
	if e := op.GetError(); e != nil {
		return status.Error(codes.Code(e.GetCode()), fmt.Sprintf("%s failed: %s", op.GetName(), e.GetMessage()))
	}
	return nil
}
