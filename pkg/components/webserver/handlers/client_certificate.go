package handlers

import (
	"time"

	"github.com/go-fuego/fuego"

	"github.com/vatesfr/vmk-engine/pkg/components/webserver/middlewares"
	"github.com/vatesfr/vmk-engine/pkg/strategies"
)

type ClientCertificateHandler struct {
	issuer strategies.ForIssuingClientCertificates
}

// ClientCertificateRenewalParams carries the signing request of the new certificate.
type ClientCertificateRenewalParams struct {
	// CSR is a PEM CERTIFICATE REQUEST for a new key, with the same subject and
	// subject alternative names as the client certificate of the request.
	CSR string `json:"csr" validate:"required" description:"PEM certificate signing request for a new key, with the subject and SANs of the current client certificate"`
}

type ClientCertificate struct {
	// Certificate is the PEM certificate, followed by its intermediates, if any.
	Certificate string    `json:"certificate" description:"PEM certificate, followed by its intermediate CA certificates if any"`
	NotAfter    time.Time `json:"not_after" description:"Expiry of the certificate"`
}

func NewClientCertificateHandler(issuer strategies.ForIssuingClientCertificates) ClientCertificateHandler {
	return ClientCertificateHandler{issuer: issuer}
}

func (h ClientCertificateHandler) RenewClientCertificate(c fuego.ContextWithBody[ClientCertificateRenewalParams]) (ClientCertificate, error) {
	params, err := c.Body()
	if err != nil {
		return ClientCertificate{}, toHTTPError(err)
	}
	current, ok := middlewares.ClientCertificate(c.Context())
	if !ok {
		return ClientCertificate{}, fuego.UnauthorizedError{Title: "Unauthorized", Detail: "renewing requires a client certificate"}
	}
	issued, err := h.issuer.RenewClientCertificate(c.Context(), current, []byte(params.CSR))
	if err != nil {
		return ClientCertificate{}, toHTTPError(err)
	}
	return ClientCertificate{Certificate: string(issued.CertificatePEM), NotAfter: issued.NotAfter}, nil
}
