package management_kubernetes_client

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vatesfr/vmk-engine/pkg/strategies"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	certManagerGroup = "cert-manager.io"
	// ClientIdentityAnnotation records which client asked for a CertificateRequest.
	ClientIdentityAnnotation = "vmk.vates.tech/client-identity"
	certificateRequestLabel  = "vmk.vates.tech/client-certificate"

	conditionDenied         = "Denied"
	conditionInvalidRequest = "InvalidRequest"
	conditionReady          = "Ready"
	reasonFailed            = "Failed"
)

// CertificateRequestGVK is the cert-manager CertificateRequest kind. It is
// handled as unstructured data to avoid depending on the cert-manager module.
var CertificateRequestGVK = schema.GroupVersionKind{Group: certManagerGroup, Version: "v1", Kind: "CertificateRequest"}

// IssuerRef names the cert-manager issuer that signs client certificates.
type IssuerRef struct {
	Name string
	// Kind is Issuer or ClusterIssuer.
	Kind string
}

// CertificateRequestClient signs client certificates with cert-manager: it
// creates a CertificateRequest, waits for it to be signed, then deletes it.
// The CA key stays with cert-manager.
type CertificateRequestClient struct {
	kubernetesClient client.Client
	namespace        string
	issuer           IssuerRef
	timeout          time.Duration
	pollInterval     time.Duration
}

var _ strategies.ForSigningCertificateRequests = CertificateRequestClient{}

// NewCertificateRequestClient creates CertificateRequests in namespace, the
// namespace of the issuer when it is an Issuer.
func NewCertificateRequestClient(kubernetesClient client.Client, namespace string, issuer IssuerRef, timeout time.Duration) CertificateRequestClient {
	return CertificateRequestClient{
		kubernetesClient: kubernetesClient, namespace: namespace, issuer: issuer,
		timeout: timeout, pollInterval: 500 * time.Millisecond,
	}
}

func (c CertificateRequestClient) SignClientCertificate(
	ctx context.Context, csrPEM []byte, identity string, duration time.Duration,
) ([]byte, error) {
	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(CertificateRequestGVK)
	request.SetNamespace(c.namespace)
	request.SetGenerateName("vmk-engine-client-")
	request.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "vmk-engine", certificateRequestLabel: "true"})
	request.SetAnnotations(map[string]string{ClientIdentityAnnotation: identity})
	request.Object["spec"] = map[string]any{
		// The API field is []byte: JSON carries it in base64.
		"request":  base64.StdEncoding.EncodeToString(csrPEM),
		"duration": duration.String(),
		"isCA":     false,
		"usages":   []any{"client auth", "digital signature"},
		"issuerRef": map[string]any{
			"name":  c.issuer.Name,
			kindKey: c.issuer.Kind,
			"group": certManagerGroup,
		},
	}
	if err := c.kubernetesClient.Create(ctx, request); err != nil {
		return nil, fmt.Errorf("%w: create CertificateRequest: %w", strategies.ErrClientCertificateIssuanceFailed, err)
	}
	key := client.ObjectKeyFromObject(request)
	defer c.delete(key)

	waitCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()
	for {
		certificate, done, err := c.signed(waitCtx, key)
		if done {
			return certificate, err
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("%w: CertificateRequest %s after %s", strategies.ErrClientCertificateIssuanceTimeout, key, c.timeout)
		case <-ticker.C:
		}
	}
}

// signed reports whether the request reached a final state: signed, denied or failed.
func (c CertificateRequestClient) signed(ctx context.Context, key client.ObjectKey) ([]byte, bool, error) {
	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(CertificateRequestGVK)
	if err := c.kubernetesClient.Get(ctx, key, request); err != nil {
		if ctx.Err() != nil {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("%w: get CertificateRequest %s: %w", strategies.ErrClientCertificateIssuanceFailed, key, err)
	}

	encoded, _, _ := unstructured.NestedString(request.Object, "status", "certificate")
	if encoded != "" {
		certificate, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, true, fmt.Errorf("%w: decode the certificate of %s: %w", strategies.ErrClientCertificateIssuanceFailed, key, err)
		}
		return certificate, true, nil
	}

	conditions, _, _ := unstructured.NestedSlice(request.Object, "status", "conditions")
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		conditionType, _ := condition["type"].(string)
		status, _ := condition["status"].(string)
		reason, _ := condition["reason"].(string)
		message, _ := condition["message"].(string)
		rejected := (conditionType == conditionDenied || conditionType == conditionInvalidRequest) && status == string(metav1.ConditionTrue)
		failed := conditionType == conditionReady && status == string(metav1.ConditionFalse) && (reason == reasonFailed || reason == conditionDenied)
		if rejected || failed {
			return nil, true, fmt.Errorf("%w: CertificateRequest %s %s: %s: %s",
				strategies.ErrClientCertificateIssuanceFailed, key, conditionType, reason, message)
		}
	}
	return nil, false, nil
}

// delete removes the request once answered: cert-manager does not clean up
// CertificateRequests created outside a Certificate.
func (c CertificateRequestClient) delete(key client.ObjectKey) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(CertificateRequestGVK)
	request.SetNamespace(key.Namespace)
	request.SetName(key.Name)
	if err := c.kubernetesClient.Delete(ctx, request); err != nil && !apierrors.IsNotFound(err) {
		slog.Error("Cannot delete the CertificateRequest of a client certificate renewal", "request", key.String(), "error", err)
	}
}
