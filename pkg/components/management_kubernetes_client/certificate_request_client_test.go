package management_kubernetes_client

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/vatesfr/vmk-engine/pkg/strategies"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	testCertificateNamespace = "vmk-system"
	testSignedPEM            = "-----BEGIN CERTIFICATE-----\nsigned\n-----END CERTIFICATE-----\n"
)

// certManager answers CertificateRequests on their second read, as the
// cert-manager controller would after a while.
type certManager struct {
	status map[string]any
	reads  int
}

func condition(conditionType, status, reason string) map[string]any {
	return map[string]any{"type": conditionType, "status": status, "reason": reason, "message": "from the test"}
}

func newCertificateRequestTestClient(t *testing.T, manager *certManager) (client.WithWatch, CertificateRequestClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(CertificateRequestGVK, &unstructured.Unstructured{})
	listGVK := CertificateRequestGVK
	listGVK.Kind += "List"
	scheme.AddKnownTypeWithName(listGVK, &unstructured.UnstructuredList{})
	kube := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			manager.reads++
			if request, ok := obj.(*unstructured.Unstructured); ok && manager.reads > 1 && manager.status != nil {
				request.Object["status"] = manager.status
			}
			return nil
		},
	}).Build()
	signer := NewCertificateRequestClient(kube, testCertificateNamespace, IssuerRef{Name: "vmk-engine-client-ca", Kind: "Issuer"}, time.Second)
	signer.pollInterval = 10 * time.Millisecond
	return kube, signer
}

func certificateRequests(t *testing.T, kube client.Client) []unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	listGVK := CertificateRequestGVK
	listGVK.Kind += "List"
	list.SetGroupVersionKind(listGVK)
	require.NoError(t, kube.List(context.Background(), list, client.InNamespace(testCertificateNamespace)))
	return list.Items
}

func TestSignClientCertificateReturnsSignedCertificateAndDeletesRequest(t *testing.T) {
	manager := &certManager{status: map[string]any{"certificate": base64.StdEncoding.EncodeToString([]byte(testSignedPEM))}}
	var created *unstructured.Unstructured
	kube, signer := newCertificateRequestTestClient(t, manager)
	signer.kubernetesClient = interceptor.NewClient(kube, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			created = obj.(*unstructured.Unstructured).DeepCopy()
			return c.Create(ctx, obj, opts...)
		},
	})

	certificate, err := signer.SignClientCertificate(context.Background(), []byte("csr"), "xo", 720*time.Hour)

	require.NoError(t, err)
	assert.Equal(t, testSignedPEM, string(certificate))
	require.NotNil(t, created)
	assert.Equal(t, "xo", created.GetAnnotations()[ClientIdentityAnnotation])
	spec, _, _ := unstructured.NestedMap(created.Object, "spec")
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("csr")), spec["request"])
	assert.Equal(t, "720h0m0s", spec["duration"])
	assert.Equal(t, false, spec["isCA"])
	assert.Equal(t, []any{"client auth", "digital signature"}, spec["usages"])
	assert.Equal(t, map[string]any{"name": "vmk-engine-client-ca", kindKey: "Issuer", "group": "cert-manager.io"}, spec["issuerRef"])
	assert.Empty(t, certificateRequests(t, kube), "the CertificateRequest must be deleted")
}

func TestSignClientCertificateFailsOnDeniedOrFailedRequest(t *testing.T) {
	for name, condition := range map[string]map[string]any{
		"denied":          condition(conditionDenied, "True", "PolicyDenied"),
		"invalid request": condition("InvalidRequest", "True", "BadCSR"),
		"failed":          condition(conditionReady, "False", reasonFailed),
	} {
		t.Run(name, func(t *testing.T) {
			kube, signer := newCertificateRequestTestClient(t, &certManager{status: map[string]any{"conditions": []any{condition}}})

			_, err := signer.SignClientCertificate(context.Background(), []byte("csr"), "xo", time.Hour)

			assert.ErrorIs(t, err, strategies.ErrClientCertificateIssuanceFailed)
			assert.Empty(t, certificateRequests(t, kube))
		})
	}
}

func TestSignClientCertificateTimesOutWhilePending(t *testing.T) {
	pending := map[string]any{"conditions": []any{condition(conditionReady, "False", "Pending")}}
	kube, signer := newCertificateRequestTestClient(t, &certManager{status: pending})
	signer.timeout = 50 * time.Millisecond

	_, err := signer.SignClientCertificate(context.Background(), []byte("csr"), "xo", time.Hour)

	assert.ErrorIs(t, err, strategies.ErrClientCertificateIssuanceTimeout)
	assert.Empty(t, certificateRequests(t, kube))
}

func TestSignClientCertificateFailsWhenCreationIsRefused(t *testing.T) {
	kube, signer := newCertificateRequestTestClient(t, &certManager{})
	signer.kubernetesClient = interceptor.NewClient(kube, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return errors.New("forbidden")
		},
	})

	_, err := signer.SignClientCertificate(context.Background(), []byte("csr"), "xo", time.Hour)

	assert.ErrorIs(t, err, strategies.ErrClientCertificateIssuanceFailed)
}
