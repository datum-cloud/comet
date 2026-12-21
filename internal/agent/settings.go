// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
)

// settings are what a session is opened with. A change to any of them opens a
// new session.
type settings struct {
	uid    types.UID
	serial string
	config gnmi.Config

	// The Secret values that config's certificates were parsed from. Only
	// equal reads them.
	caBundle, certificate, key []byte
}

func (s *settings) equal(o settings) bool {
	return s.uid == o.uid && s.serial == o.serial &&
		slices.Equal(s.config.Addresses, o.config.Addresses) &&
		s.config.Port == o.config.Port &&
		s.config.ServerName == o.config.ServerName &&
		s.config.Username == o.config.Username &&
		s.config.Password == o.config.Password &&
		bytes.Equal(s.caBundle, o.caBundle) &&
		bytes.Equal(s.certificate, o.certificate) &&
		bytes.Equal(s.key, o.key)
}

// settingsError is why an element's settings cannot open a session. It holds
// no Secret value.
type settingsError struct{ reason, message string }

func (e *settingsError) Error() string { return e.message }

// loadSettings builds the settings for element from status.resolved and the
// Secrets it names. The error is a *settingsError when the element or a
// Secret has to change, and another error when the API server did not answer.
func loadSettings(ctx context.Context, secrets client.Reader, element *cometv1alpha1.NetworkElement) (settings, error) {
	resolved := element.Status.Resolved
	var missing []string
	if resolved == nil || resolved.GNMI == nil || len(resolved.GNMI.Addresses) == 0 {
		missing = append(missing, "gnmi.addresses")
	}
	if resolved == nil || resolved.GNMI == nil || resolved.GNMI.Port == 0 {
		missing = append(missing, "gnmi.port")
	}
	if resolved == nil || resolved.GNMI == nil || resolved.GNMI.CABundleRef == nil {
		missing = append(missing, "gnmi.caBundleRef")
	}
	if resolved == nil || resolved.CredentialsRef == nil {
		missing = append(missing, "credentialsRef")
	}
	if len(missing) > 0 {
		return settings{}, &settingsError{cometv1alpha1.ReasonFieldUnresolved, "status.resolved has no " + strings.Join(missing, ", ")}
	}

	ca, err := getSecret(ctx, secrets, element.Namespace, resolved.GNMI.CABundleRef.Name)
	if err != nil {
		return settings{}, err
	}
	credentials := ca
	if resolved.CredentialsRef.Name != ca.Name {
		if credentials, err = getSecret(ctx, secrets, element.Namespace, resolved.CredentialsRef.Name); err != nil {
			return settings{}, err
		}
	}

	s := settings{
		uid:         element.UID,
		serial:      element.Spec.Serial,
		caBundle:    ca.Data[resolved.GNMI.CABundleRef.Key],
		certificate: credentials.Data[corev1.TLSCertKey],
		key:         credentials.Data[corev1.TLSPrivateKeyKey],
		config: gnmi.Config{
			Addresses:  resolved.GNMI.Addresses,
			Port:       resolved.GNMI.Port,
			ServerName: resolved.GNMI.TLSServerName,
			RootCAs:    x509.NewCertPool(),
			Username:   string(credentials.Data[corev1.BasicAuthUsernameKey]),
			Password:   string(credentials.Data[corev1.BasicAuthPasswordKey]),
		},
	}
	if !s.config.RootCAs.AppendCertsFromPEM(s.caBundle) {
		return settings{}, &settingsError{cometv1alpha1.ReasonCredentialsInvalid,
			fmt.Sprintf("Secret %s has no PEM certificate at key %s", ca.Name, resolved.GNMI.CABundleRef.Key)}
	}
	// The parser's error can quote the Secret, so it is left out.
	if s.config.Certificate, err = tls.X509KeyPair(s.certificate, s.key); err != nil {
		return settings{}, &settingsError{cometv1alpha1.ReasonCredentialsInvalid,
			fmt.Sprintf("Secret %s does not hold a certificate at %s and its key at %s", credentials.Name, corev1.TLSCertKey, corev1.TLSPrivateKeyKey)}
	}
	if s.config.Username == "" && s.config.Password != "" {
		return settings{}, &settingsError{cometv1alpha1.ReasonCredentialsInvalid,
			fmt.Sprintf("Secret %s has a password without a username", credentials.Name)}
	}

	return s, nil
}

func getSecret(ctx context.Context, secrets client.Reader, namespace, name string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := secrets.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, &settingsError{cometv1alpha1.ReasonCredentialsInvalid, fmt.Sprintf("Secret %s does not exist", name)}
	}
	if err != nil {
		return nil, fmt.Errorf("get Secret %s: %w", name, err)
	}

	return &secret, nil
}
