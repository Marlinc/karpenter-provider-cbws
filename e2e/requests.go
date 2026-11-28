//go:build e2e

package e2e

import computepb "go.cbws.cloud/api/compute/v1alpha1"

func listMachines(project, token string) *computepb.ListMachinesRequest {
	return &computepb.ListMachinesRequest{Parent: "projects/" + project, PageSize: 500, PageToken: token}
}

func deleteMachine(name string) *computepb.DeleteMachineRequest {
	return &computepb.DeleteMachineRequest{Name: name}
}
