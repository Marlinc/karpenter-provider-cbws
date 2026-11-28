package cloudprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/marlinc/karpenter-provider-cbws/pkg/apis/v1alpha1"
)

// Annotations on NodeClaims that record how their machine was created.
const (
	AnnotationNodeClassHash        = "karpenter.cbws.cloud/nodeclass-hash"
	AnnotationNodeClassHashVersion = "karpenter.cbws.cloud/nodeclass-hash-version"
	AnnotationImage                = "karpenter.cbws.cloud/image"
)

// nodeClassHashVersion changes when the hash covers other fields, so that a
// provider upgrade does not make every node drift at once: nodes with
// another version are not compared.
const nodeClassHashVersion = "v1"

// Drift reasons.
const (
	NodeClassDrift cloudprovider.DriftReason = "NodeClassDrift"
	ImageDrift     cloudprovider.DriftReason = "ImageDrift"
)

// nodeClassHash covers the fields that a running machine cannot pick up:
// changing them needs a new machine. The image is compared separately, after
// resolving {version}. SSH keys are left out: replacing every node for a new
// key is not worth it.
func nodeClassHash(spec v1alpha1.CBWSNodeClassSpec) string {
	keys := make([]string, 0, len(spec.CreateMetadata))
	for k := range spec.CreateMetadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	md := make([][2]string, 0, len(keys))
	for _, k := range keys {
		md = append(md, [2]string{strings.ToLower(k), spec.CreateMetadata[k]})
	}
	b, _ := json.Marshal(struct {
		Image          string      `json:"image"`
		ServiceAccount string      `json:"serviceAccount"`
		CreateMetadata [][2]string `json:"createMetadata"`
	}{spec.Image, spec.ServiceAccount, md})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// resolveImage replaces {version} in the image of a node class.
func resolveImage(image, version string) string {
	return strings.ReplaceAll(image, "{version}", version)
}

// IsDrifted reports a NodeClaim whose machine would be created differently
// now: its node class changed, or its image resolves to another image, such
// as after a cluster upgrade with an image of {version}.
func (c *CloudProvider) IsDrifted(ctx context.Context, nodeClaim *karpv1.NodeClaim) (cloudprovider.DriftReason, error) {
	if nodeClaim.Spec.NodeClassRef == nil {
		return "", nil
	}
	nodeClass := &v1alpha1.CBWSNodeClass{}
	if err := c.kube.Get(ctx, types.NamespacedName{Name: nodeClaim.Spec.NodeClassRef.Name}, nodeClass); err != nil {
		if apierrors.IsNotFound(err) {
			// Karpenter handles a missing node class itself.
			return "", nil
		}
		return "", fmt.Errorf("getting node class: %w", err)
	}

	ann := nodeClaim.Annotations
	if ann[AnnotationNodeClassHashVersion] == nodeClassHashVersion &&
		ann[AnnotationNodeClassHash] != "" &&
		ann[AnnotationNodeClassHash] != nodeClassHash(nodeClass.Spec) {
		return NodeClassDrift, nil
	}

	if created := ann[AnnotationImage]; created != "" {
		version, err := c.cachedVersion(ctx)
		if err != nil {
			return "", fmt.Errorf("reading the cluster version: %w", err)
		}
		if want := resolveImage(nodeClass.Spec.Image, version); want != created {
			return ImageDrift, nil
		}
	}
	return "", nil
}

// versionCache keeps the cluster version for a minute: Karpenter checks
// drift for every NodeClaim regularly.
type versionCache struct {
	mu      sync.Mutex
	version string
	at      time.Time
}

func (c *CloudProvider) cachedVersion(ctx context.Context) (string, error) {
	c.versions.mu.Lock()
	defer c.versions.mu.Unlock()
	if c.versions.version != "" && time.Since(c.versions.at) < time.Minute {
		return c.versions.version, nil
	}
	v, err := c.opts.Version(ctx)
	if err != nil {
		return "", err
	}
	c.versions.version, c.versions.at = v, time.Now()
	return v, nil
}
