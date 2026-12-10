// Package kubeapi implements the kube-api check: a full round trip against the
// Kubernetes API endpoint a backend hands back.
package kubeapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/internal/check"
)

const (
	checkName        = "kube-api"
	defaultNamespace = "access-prober"
	nonceKey         = "nonce"
	userAgent        = "access-prober/kube-api"
)

// clientConfig returns a copy of cfg that marks the check's requests in the
// target's audit log. The driver's config is left untouched.
func clientConfig(cfg *rest.Config) *rest.Config {
	out := rest.CopyConfig(cfg)
	out.UserAgent = userAgent
	return out
}

type kubeAPI struct{}

// New returns the kube-api check.
func New() check.Check { return kubeAPI{} }

func (kubeAPI) Name() string                 { return checkName }
func (kubeAPI) TargetKind() string           { return "kube" }
func (kubeAPI) Requires() []check.Capability { return []check.Capability{check.CapabilityKube} }

// ObjectName returns the name of the ConfigMap the check uses for a probe.
func ObjectName(probeID string) string {
	sum := sha256.Sum256([]byte(probeID))
	return "probe-" + hex.EncodeToString(sum[:])[:10]
}

func (kubeAPI) Run(ctx context.Context, in check.Input) check.Result {
	cfg, err := in.Backend.KubeEndpoint(ctx, in.Target.Ref)
	if err != nil {
		return check.Fail("endpoint: %v", err)
	}
	cs, err := kubernetes.NewForConfig(clientConfig(cfg))
	if err != nil {
		return check.Fail("endpoint: %v", err)
	}

	start := time.Now()

	// Discovery().ServerVersion() takes no context, so go through the REST client.
	if _, err := cs.Discovery().RESTClient().Get().AbsPath("/version").DoRaw(ctx); err != nil {
		return check.Fail("version: %v", err)
	}

	ns := in.Target.Params["namespace"]
	if ns == "" {
		ns = defaultNamespace
	}
	name := ObjectName(in.ProbeID)
	nonce, err := newNonce()
	if err != nil {
		return check.Fail("write: %v", err)
	}
	cms := cs.CoreV1().ConfigMaps(ns)
	if err := write(ctx, cms, name, nonce); err != nil {
		return check.Fail("write: %v", err)
	}

	// The object exists from here on; remove it on every path, and never let a
	// cleanup error mask the original failure.
	deleted := false
	defer func() {
		if !deleted {
			_ = cms.Delete(ctx, name, metav1.DeleteOptions{})
		}
	}()

	got, err := cms.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return check.Fail("read: %v", err)
	}
	if got.Data[nonceKey] != nonce {
		return check.Fail("read: nonce mismatch")
	}

	if err := cms.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return check.Fail("delete: %v", err)
	}
	deleted = true

	review, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return check.Fail("identity: %v", err)
	}
	user := review.Status.UserInfo.Username
	if want := in.Target.Params["expectUser"]; want != "" && want != user {
		return check.Fail("identity: expected user %q, got %q", want, user)
	}

	res := check.Pass("ok as " + user)
	res.Observations = map[string]float64{"roundtrip_seconds": time.Since(start).Seconds()}
	return res
}

// write creates the probe ConfigMap, or updates it if a previous run left it behind.
func write(ctx context.Context, cms interface {
	Create(context.Context, *corev1.ConfigMap, metav1.CreateOptions) (*corev1.ConfigMap, error)
	Update(context.Context, *corev1.ConfigMap, metav1.UpdateOptions) (*corev1.ConfigMap, error)
}, name, nonce string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "access-prober"},
		},
		Data: map[string]string{nonceKey: nonce},
	}
	_, err := cms.Create(ctx, cm, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	}
	return err
}

func newNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}
