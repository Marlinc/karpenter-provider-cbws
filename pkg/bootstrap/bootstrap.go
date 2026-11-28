// Package bootstrap joins new machines to the cluster with kubeadm.
package bootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClusterInfo returns the API server endpoint and the CA public key hash
// that kubeadm uses for discovery, from the public cluster-info config map
// of a kubeadm cluster.
func ClusterInfo(ctx context.Context, c client.Reader) (endpoint, caHash string, err error) {
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-public", Name: "cluster-info"}, cm); err != nil {
		return "", "", fmt.Errorf("reading kube-public/cluster-info (is this a kubeadm cluster?): %w", err)
	}
	cfg, err := clientcmd.Load([]byte(cm.Data["kubeconfig"]))
	if err != nil {
		return "", "", fmt.Errorf("parsing cluster-info: %w", err)
	}
	for _, cluster := range cfg.Clusters {
		u, err := url.Parse(cluster.Server)
		if err != nil {
			return "", "", fmt.Errorf("parsing cluster-info server: %w", err)
		}
		block, _ := pem.Decode(cluster.CertificateAuthorityData)
		if block == nil {
			return "", "", fmt.Errorf("cluster-info has no CA certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", "", fmt.Errorf("parsing cluster-info CA: %w", err)
		}
		sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		return u.Host, "sha256:" + hex.EncodeToString(sum[:]), nil
	}
	return "", "", fmt.Errorf("cluster-info has no cluster")
}

// LabelNodeClaim is set on a bootstrap token to the name of the NodeClaim it
// was created for, so the token can be deleted once the node has joined.
const LabelNodeClaim = "karpenter.cbws.cloud/nodeclaim"

// DeleteTokens deletes the bootstrap tokens created for a NodeClaim.
func DeleteTokens(ctx context.Context, c client.Client, nodeClaim string) error {
	return c.DeleteAllOf(ctx, &corev1.Secret{},
		client.InNamespace("kube-system"),
		client.MatchingLabels{LabelNodeClaim: nodeClaim},
	)
}

// CreateToken creates a kubeadm bootstrap token for a NodeClaim that expires
// after ttl. The expiry is a safety net: the token is deleted as soon as the
// node has joined.
func CreateToken(ctx context.Context, c client.Client, ttl time.Duration, nodeClaim string) (string, error) {
	id, err := randomToken(6)
	if err != nil {
		return "", err
	}
	secret, err := randomToken(16)
	if err != nil {
		return "", err
	}
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system",
			Name:      "bootstrap-token-" + id,
			Labels:    map[string]string{LabelNodeClaim: nodeClaim},
		},
		Type: corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"description":                    "karpenter-provider-cbws " + nodeClaim,
			"token-id":                       id,
			"token-secret":                   secret,
			"expiration":                     time.Now().Add(ttl).UTC().Format(time.RFC3339),
			"usage-bootstrap-authentication": "true",
			"usage-bootstrap-signing":        "true",
			"auth-extra-groups":              "system:bootstrappers:kubeadm:default-node-token",
		},
	}
	if err := c.Create(ctx, s); err != nil {
		return "", fmt.Errorf("creating bootstrap token: %w", err)
	}
	return id + "." + secret, nil
}

func randomToken(n int) (string, error) {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b), nil
}

// JoinOptions are the inputs of the join userdata.
type JoinOptions struct {
	ProviderID string
	// Version is the cluster's Kubernetes version, such as v1.35.6. It is
	// used when the image lacks kubeadm and the kubelet.
	Version  string
	Endpoint string
	Token    string
	CAHash   string
	// Taints are registered with the node, together with the taint Karpenter
	// requires on unregistered nodes.
	Taints  []corev1.Taint
	Labels  map[string]string
	SSHKeys []string
}

// JoinUserdata returns multipart cloud-init userdata that joins the machine
// with kubeadm.
func JoinUserdata(o JoinOptions) (string, error) {
	v, minor, err := kubeVersion(o.Version)
	if err != nil {
		return "", err
	}

	var taints strings.Builder
	for _, t := range o.Taints {
		fmt.Fprintf(&taints, "    - key: %q\n      effect: %q\n", t.Key, t.Effect)
		if t.Value != "" {
			fmt.Fprintf(&taints, "      value: %q\n", t.Value)
		}
	}
	var labels []string
	for k, val := range o.Labels {
		labels = append(labels, k+"="+val)
	}
	nodeLabels := ""
	if len(labels) > 0 {
		nodeLabels = fmt.Sprintf("    - name: node-labels\n      value: %q\n", strings.Join(labels, ","))
	}

	script := fmt.Sprintf(`#!/bin/bash
set -eux
PROVIDER_ID=%q

swapoff -a
modprobe overlay
modprobe br_netfilter
printf 'net.ipv4.ip_forward = 1\nnet.bridge.bridge-nf-call-iptables = 1\nnet.bridge.bridge-nf-call-ip6tables = 1\n' > /etc/sysctl.d/99-k8s.conf
sysctl --system

# Images built for Kubernetes nodes have all of this already.
if ! command -v kubeadm >/dev/null || ! command -v kubelet >/dev/null; then
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y containerd apt-transport-https ca-certificates curl gpg
mkdir -p /etc/containerd
containerd config default > /etc/containerd/config.toml
sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
systemctl restart containerd
mkdir -p /etc/apt/keyrings
curl -fsSL https://pkgs.k8s.io/core:/stable:/v%[2]s/deb/Release.key | gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo 'deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v%[2]s/deb/ /' > /etc/apt/sources.list.d/kubernetes.list
apt-get update
apt-get install -y 'kubelet=%[3]s-*' 'kubeadm=%[3]s-*'
fi

cat > /root/join.yaml <<J
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: %[4]s
    token: %[5]s
    caCertHashes:
      - %[6]s
nodeRegistration:
  taints:
%[7]s  kubeletExtraArgs:
    - name: cloud-provider
      value: external
    - name: provider-id
      value: $PROVIDER_ID
%[8]sJ
kubeadm join --config /root/join.yaml
`, o.ProviderID, minor, v, o.Endpoint, o.Token, o.CAHash, taints.String(), nodeLabels)

	return multipartUserdata(script, o.SSHKeys)
}

func kubeVersion(version string) (full, minor string, err error) {
	v := strings.TrimPrefix(version, "v")
	if i := strings.IndexAny(v, "+-"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		return "", "", fmt.Errorf("unexpected Kubernetes version %q", version)
	}
	return v, parts[0] + "." + parts[1], nil
}

func multipartUserdata(script string, sshKeys []string) (string, error) {
	cloudConfig := "#cloud-config\n"
	if len(sshKeys) > 0 {
		cloudConfig += "ssh_authorized_keys:\n"
		for _, k := range sshKeys {
			cloudConfig += fmt.Sprintf("  - %q\n", strings.TrimSpace(k))
		}
		cloudConfig += fmt.Sprintf("merge_how: %q\n", "list(append)+dict(no_replace,recurse_list)+str()")
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%q\nMIME-Version: 1.0\n\n", w.Boundary())
	for _, part := range []struct{ contentType, body string }{
		{"text/x-shellscript", script},
		{"text/cloud-config", cloudConfig},
	} {
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", part.contentType+`; charset="utf-8"`)
		h.Set("MIME-Version", "1.0")
		pw, err := w.CreatePart(h)
		if err != nil {
			return "", err
		}
		if _, err := pw.Write([]byte(part.body)); err != nil {
			return "", err
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}
