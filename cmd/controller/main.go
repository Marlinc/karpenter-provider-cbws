// Command controller runs Karpenter with the CBWS cloud provider.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/samber/lo"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	"go.cbws.cloud/sdk/option"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/overlay"
	"sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/operator"

	"github.com/marlinc/karpenter-provider-cbws/pkg/cbws"
	cbwscloud "github.com/marlinc/karpenter-provider-cbws/pkg/cloudprovider"
	"github.com/marlinc/karpenter-provider-cbws/pkg/controllers/bootstraptoken"
	"github.com/marlinc/karpenter-provider-cbws/pkg/controllers/nodeclass"
	"github.com/marlinc/karpenter-provider-cbws/pkg/instancetypes"
)

// Version is set at build time.
var Version = "dev"

func main() {
	ctx, op := operator.NewOperator()
	logger := log.FromContext(ctx)

	project := strings.TrimPrefix(os.Getenv("CBWS_PROJECT"), "projects/")
	if project == "" {
		logger.Error(nil, "CBWS_PROJECT is required")
		os.Exit(1)
	}
	pricing, err := loadPricing(os.Getenv("CBWS_PRICING_FILE"))
	if err != nil {
		logger.Error(err, "loading pricing")
		os.Exit(1)
	}
	if os.Getenv("CBWS_PRICING_FILE") == "" {
		logger.Info("CBWS_PRICING_FILE is not set: every family gets the same default rate, so Karpenter only compares sizes")
	}

	sdk, err := computesdk.NewClient(ctx, project, option.WithUserAgent("karpenter-provider-cbws/"+Version))
	if err != nil {
		logger.Error(err, "creating the CBWS compute client")
		os.Exit(1)
	}

	kube := op.KubernetesInterface
	provider := cbwscloud.New(op.GetClient(), cbws.NewCompute(sdk), cbwscloud.Options{
		Project:       project,
		MachinePrefix: env("CBWS_MACHINE_PREFIX", "karpenter-"),
		Pricing:       pricing,
		APIReader:     op.Manager.GetAPIReader(),
		Version: func(context.Context) (string, error) {
			v, err := kube.Discovery().ServerVersion()
			if err != nil {
				return "", err
			}
			return v.GitVersion, nil
		},
	})

	if err := (&nodeclass.Controller{Client: op.GetClient()}).Register(op.Manager); err != nil {
		logger.Error(err, "registering the node class controller")
		os.Exit(1)
	}
	if err := (&bootstraptoken.Controller{Client: op.GetClient()}).Register(op.Manager); err != nil {
		logger.Error(err, "registering the bootstrap token controller")
		os.Exit(1)
	}

	cloudProvider := overlay.Decorate(provider, op.GetClient(), op.InstanceTypeStore)
	repairPolicyMatcher := lo.Must(health.NewRepairPolicyMatcher(ctx, cloudProvider))
	clusterState := state.NewCluster(op.Clock, op.GetClient(), cloudProvider, state.WithRepairPolicyMatcher(repairPolicyMatcher))
	op.
		WithControllers(ctx, controllers.NewControllers(
			ctx,
			op.Manager,
			op.Clock,
			op.GetClient(),
			op.EventRecorder,
			cloudProvider,
			provider,
			clusterState,
			op.InstanceTypeStore,
			op.PredictionStore,
		)...).Start(ctx)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadPricing reads a StaticPricing JSON file. Without a file, every family
// uses the same default rate.
func loadPricing(path string) (instancetypes.Pricing, error) {
	if path == "" {
		return instancetypes.StaticPricing{Default: &instancetypes.FamilyRate{VCPUHour: 0.01, MemGiBHour: 0.005}}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p instancetypes.StaticPricing
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return p, nil
}
