// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
)

// ServerTLSConfig returns the TLS config a provider serves TCP with: TLS 1.3,
// the provider's certificate, and a required client certificate that chains
// to clientCAs. It refuses a nil or empty clientCAs, because Go would then
// verify client certificates against the system roots.
func ServerTLSConfig(cert tls.Certificate, clientCAs *x509.CertPool) (*tls.Config, error) {
	if isEmptyPool(clientCAs) {
		return nil, errors.New("server TLS config: no client CAs")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	}, nil
}

// ClientTLSConfig returns the TLS config a client dials a provider with over
// TCP: TLS 1.3, the client's certificate, and a provider certificate that
// chains to rootCAs and is valid for serverName. It refuses a nil or empty
// rootCAs, because Go would then verify the provider against the system
// roots.
func ClientTLSConfig(cert tls.Certificate, rootCAs *x509.CertPool, serverName string) (*tls.Config, error) {
	if isEmptyPool(rootCAs) {
		return nil, errors.New("client TLS config: no root CAs")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      rootCAs,
		ServerName:   serverName,
	}, nil
}

// checkServerTLS refuses a server config that would accept a client
// certificate from anywhere but the provider's own CAs.
func checkServerTLS(cfg *tls.Config) error {
	switch {
	case cfg == nil:
		return errors.New("TCP needs an mTLS config")
	case cfg.ClientAuth != tls.RequireAndVerifyClientCert:
		return errors.New("the TLS config must require and verify client certificates")
	case isEmptyPool(cfg.ClientCAs):
		return errors.New("the TLS config has no client CAs, so the system roots would be trusted")
	case cfg.GetConfigForClient != nil:
		return errors.New("the TLS config sets GetConfigForClient, which could replace the client CAs")
	}
	return nil
}

// checkClientTLS refuses a client config that would accept a provider
// certificate from anywhere but the provider CAs, or that presents no client
// certificate.
func checkClientTLS(cfg *tls.Config) error {
	switch {
	case cfg == nil:
		return errors.New("TCP needs an mTLS config")
	case cfg.InsecureSkipVerify:
		return errors.New("the TLS config skips server verification")
	case isEmptyPool(cfg.RootCAs):
		return errors.New("the TLS config has no root CAs, so the system roots would be trusted")
	case len(cfg.Certificates) == 0 && cfg.GetClientCertificate == nil:
		return errors.New("the TLS config has no client certificate")
	}
	return nil
}

func isEmptyPool(p *x509.CertPool) bool {
	return p == nil || p.Equal(x509.NewCertPool())
}
