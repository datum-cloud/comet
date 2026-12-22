// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// Target says which element to connect to. With Addresses or PlatformFile
// set, the element is reached by those flags and no cluster is read: Element
// is then only the name errors use. Otherwise Element names a NetworkElement
// in the cluster.
type Target struct {
	// Element is the NetworkElement's name.
	Element string

	// Namespace is the element's namespace. Empty means the namespace of
	// the kubeconfig context.
	Namespace string

	// Context is the kubeconfig context. Empty means the config file's, and
	// then the kubeconfig's current context.
	Context string

	// Addresses, Port and TLSServerName reach an element outside a cluster.
	// Port defaults to the gNMI port the controller resolves by default.
	Addresses     []string
	Port          int32
	TLSServerName string

	// PlatformFile is a Platform manifest on disk, for an element outside a
	// cluster.
	PlatformFile string

	// Reader replaces the cluster client built from the kubeconfig, for
	// tests and for callers that have one. Namespace is then required.
	Reader client.Reader
}

// AddFlags registers the flags that fill t on fs.
func (t *Target) AddFlags(fs *pflag.FlagSet) {
	fs.StringVarP(&t.Namespace, "namespace", "n", "", "Namespace of the element (default: the kubeconfig context's namespace)")
	fs.StringVar(&t.Context, "context", "", "Kubeconfig context (default: the config file's context, then the current context)")
	fs.StringSliceVar(&t.Addresses, "address", nil, "Reach the element at this address or host name instead of reading it from the cluster; repeat to try several in order")
	fs.Int32Var(&t.Port, "port", 0, fmt.Sprintf("gNMI port, with --address (default %d)", cometv1alpha1.DefaultGNMIPort))
	fs.StringVar(&t.TLSServerName, "tls-server-name", "", "Name the element's certificate must carry, with --address (default: the address)")
	fs.StringVar(&t.PlatformFile, "platform-file", "", "Platform manifest file, with --address")
}

// offCluster reports whether t reaches the element by flags.
func (t *Target) offCluster() bool {
	return len(t.Addresses) > 0 || t.PlatformFile != "" || t.Port != 0 || t.TLSServerName != ""
}

// Connection is an open gNMI session to one element and the provider that
// serves its platform.
type Connection struct {
	// Session is the gNMI session to the element.
	Session *gnmi.Session

	// Provider calls the provider binary running for this connection.
	Provider *providerv1alpha1.Client

	// Declaration is what the provider declares for the platform.
	Declaration *providerv1alpha1.Declaration

	// Platform is the element's Platform, from the cluster or the manifest
	// file.
	Platform *cometv1alpha1.Platform

	// Element is the NetworkElement read from the cluster. It is nil for an
	// element reached by flags.
	Element *cometv1alpha1.NetworkElement
}

// Connect starts the provider binary configured for the element's platform
// and opens a gNMI session to the element with the configured credentials.
// The returned function closes the session, stops the provider and removes
// its socket directory. The same happens when ctx ends, but only the returned
// function waits for it, so call it before the process exits.
//
// It opens no gNMI connection unless the provider's declaration for
// Platform.spec.providerPlatform carries Platform.spec.semanticsVersion.
func Connect(ctx context.Context, cfg *Config, target Target) (*Connection, func(), error) {
	conn := &Connection{}
	reach, err := resolve(ctx, cfg, &target, conn)
	if err != nil {
		return nil, nil, err
	}
	platform := conn.Platform

	binary, err := cfg.providerBinary(platform.Spec.Provider)
	if err != nil {
		return nil, nil, fmt.Errorf("platform %s: %w", platform.Name, err)
	}
	creds, err := cfg.credentials()
	if err != nil {
		return nil, nil, err
	}

	provider, err := StartProvider(ctx, binary)
	if err != nil {
		return nil, nil, err
	}
	conn.Provider = provider.Client
	conn.Declaration, err = pinnedDeclaration(platform, provider.Declarations)
	if err != nil {
		provider.Stop()

		return nil, nil, err
	}

	conn.Session, err = gnmi.Dial(ctx, gnmi.Config{
		Addresses:   reach.Addresses,
		Port:        reach.Port,
		ServerName:  reach.TLSServerName,
		RootCAs:     creds.rootCAs,
		Certificate: creds.certificate,
		Username:    creds.username,
		Password:    creds.password,
	})
	if err != nil {
		provider.Stop()

		return nil, nil, fmt.Errorf("connect to %s: %w", target.describe(), err)
	}

	release := context.AfterFunc(ctx, conn.Session.Close)

	return conn, func() {
		release()
		conn.Session.Close()
		provider.Stop()
	}, nil
}

// describe names the element in an error.
func (t *Target) describe() string {
	switch {
	case t.Element == "":
		return "the element"
	case t.Namespace == "":
		return "element " + t.Element
	default:
		return "element " + t.Namespace + "/" + t.Element
	}
}

// resolve fills conn.Platform, and conn.Element for an element in a cluster,
// and returns where to reach the element.
func resolve(ctx context.Context, cfg *Config, target *Target, conn *Connection) (*cometv1alpha1.GNMIReach, error) {
	if target.offCluster() {
		if len(target.Addresses) == 0 || target.PlatformFile == "" {
			return nil, errors.New("--address and --platform-file go together: an element outside a cluster needs both")
		}
		platform, err := readPlatform(target.PlatformFile)
		if err != nil {
			return nil, err
		}
		conn.Platform = platform
		port := target.Port
		if port == 0 {
			port = cometv1alpha1.DefaultGNMIPort
		}

		return &cometv1alpha1.GNMIReach{Addresses: target.Addresses, Port: port, TLSServerName: target.TLSServerName}, nil
	}

	if target.Element == "" {
		return nil, errors.New("no element named")
	}
	reader := target.Reader
	if reader == nil {
		kubeContext := target.Context
		if kubeContext == "" {
			kubeContext = cfg.Context
		}
		c, namespace, err := NewClusterClient(kubeContext)
		if err != nil {
			return nil, err
		}
		reader = c
		if target.Namespace == "" {
			target.Namespace = namespace
		}
	}
	if target.Namespace == "" {
		return nil, errors.New("no namespace for " + target.describe())
	}

	element := &cometv1alpha1.NetworkElement{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: target.Element}, element); err != nil {
		return nil, fmt.Errorf("read %s: %w", target.describe(), err)
	}
	conn.Element = element
	resolved := element.Status.Resolved
	switch {
	case resolved == nil || resolved.GNMI == nil || len(resolved.GNMI.Addresses) == 0:
		return nil, fmt.Errorf("%s has no resolved gNMI address in status.resolved: give it one in its spec or a NetworkElementBinding, or use --address", target.describe())
	case resolved.PlatformRef == nil:
		return nil, fmt.Errorf("%s has no resolved platform in status.resolved: give it one in its spec or a NetworkElementBinding", target.describe())
	}
	platform := &cometv1alpha1.Platform{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: resolved.PlatformRef.Name}, platform); err != nil {
		return nil, fmt.Errorf("read platform %s of %s: %w", resolved.PlatformRef.Name, target.describe(), err)
	}
	conn.Platform = platform

	reach := resolved.GNMI.DeepCopy()
	if reach.Port == 0 {
		reach.Port = cometv1alpha1.DefaultGNMIPort
	}

	return reach, nil
}

// pinnedDeclaration returns the declaration that platform names, and refuses
// a provider that makes none or declares another semantics version.
func pinnedDeclaration(platform *cometv1alpha1.Platform, declarations []*providerv1alpha1.Declaration) (*providerv1alpha1.Declaration, error) {
	spec := platform.Spec
	for _, d := range declarations {
		if d.GetName() != spec.ProviderPlatform {
			continue
		}
		if d.GetSemanticsVersion() != spec.SemanticsVersion {
			return nil, fmt.Errorf("platform %s pins semantics version %q of %q, but provider %q declares %q", platform.Name, spec.SemanticsVersion, spec.ProviderPlatform, spec.Provider, d.GetSemanticsVersion())
		}

		return d, nil
	}

	return nil, fmt.Errorf("provider %q declares no platform %q, which platform %s names", spec.Provider, spec.ProviderPlatform, platform.Name)
}

// readPlatform reads a Platform manifest. An unknown field is an error.
func readPlatform(path string) (*cometv1alpha1.Platform, error) {
	raw, err := readBounded(path)
	if err != nil {
		return nil, fmt.Errorf("read the platform file: %w", err)
	}
	platform := &cometv1alpha1.Platform{}
	if err := yaml.UnmarshalStrict(raw, platform); err != nil {
		return nil, fmt.Errorf("platform file %s: %w", path, err)
	}
	want := cometv1alpha1.GroupVersion.WithKind("Platform")
	if got := platform.GroupVersionKind(); got != want {
		return nil, fmt.Errorf("platform file %s holds %s %s, want %s %s", path, got.GroupVersion(), got.Kind, want.GroupVersion(), want.Kind)
	}
	spec := platform.Spec
	if spec.Provider == "" || spec.ProviderPlatform == "" || spec.SemanticsVersion == "" {
		return nil, fmt.Errorf("platform file %s: spec.provider, spec.providerPlatform and spec.semanticsVersion are required", path)
	}
	if platform.Name == "" {
		platform.Name = path
	}

	return platform, nil
}

// NewClusterClient returns a client for the cluster of the kubeconfig context
// kubeContext, or of the current context when it is empty, and that context's
// namespace. The kubeconfig is found the way kubectl finds it. The client
// knows comet's API group only.
func NewClusterClient(kubeContext string) (client.Client, string, error) {
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext},
	)
	restConfig, err := loader.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("load the kubeconfig: %w", err)
	}
	namespace, _, err := loader.Namespace()
	if err != nil {
		return nil, "", fmt.Errorf("load the kubeconfig: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		return nil, "", err
	}
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return nil, "", fmt.Errorf("create the cluster client: %w", err)
	}

	return c, namespace, nil
}
