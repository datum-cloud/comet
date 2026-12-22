// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"fmt"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// requestTimeout bounds each request to the cluster, so a command does not
// hang on an API server that stopped answering.
const requestTimeout = 30 * time.Second

// clusterOptions are the flags that choose the cluster and namespace a
// command reads.
type clusterOptions struct {
	context   string
	namespace string
}

func (o *clusterOptions) addFlags(f *pflag.FlagSet) {
	f.StringVar(&o.context, "context", "", "kubeconfig context to use (default: the current context)")
	f.StringVarP(&o.namespace, "namespace", "n", "", "namespace to read (default: the context's namespace)")
}

// client returns a client for the cluster and the namespace to read. The
// kubeconfig comes from $KUBECONFIG, then ~/.kube/config, as it does for
// kubectl.
func (o *clusterOptions) client() (client.Client, string, error) {
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: o.context},
	)

	cfg, err := loader.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("loading kubeconfig: %w", err)
	}

	cfg.Timeout = requestTimeout

	namespace := o.namespace
	if namespace == "" {
		if namespace, _, err = loader.Namespace(); err != nil {
			return nil, "", fmt.Errorf("reading the namespace from kubeconfig: %w", err)
		}
	}

	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		return nil, "", fmt.Errorf("add %s to scheme: %w", cometv1alpha1.GroupVersion, err)
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, "", fmt.Errorf("creating the cluster client: %w", err)
	}

	return c, namespace, nil
}
