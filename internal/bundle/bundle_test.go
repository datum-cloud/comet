// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	exampleCIDR  = "192.0.2.0/24"
	apiServer    = "198.51.100.10/32"
	gnmiPort     = 9339
	providerPort = 9443
	provider     = providerName
)

// secretsRules reports whether any rule reaches Secrets.
func secretsRules(rules []rbacv1.PolicyRule) bool {
	for _, r := range rules {
		groups := r.APIGroups
		if !slices.Contains(groups, "") && !slices.Contains(groups, "*") {
			continue
		}
		if slices.Contains(r.Resources, "secrets") || slices.Contains(r.Resources, "*") {
			return true
		}
	}
	return false
}

func TestControllerHasNoSecretsAccess(t *testing.T) {
	b := render(t, "base")
	if secretsRules(get[rbacv1.ClusterRole](t, b, "ClusterRole", "comet-controller").Rules) {
		t.Error("the controller's ClusterRole grants access to Secrets")
	}
	if secretsRules(get[rbacv1.Role](t, b, "Role", "comet-controller").Rules) {
		t.Error("the controller's Role grants access to Secrets")
	}
}

func TestAgentReadsSecretsInTheInstallationNamespaceOnly(t *testing.T) {
	b := render(t, "base")
	if secretsRules(get[rbacv1.ClusterRole](t, b, "ClusterRole", "comet-agent").Rules) {
		t.Error("the agent's ClusterRole grants access to Secrets, which a ClusterRoleBinding would make cluster-wide")
	}
	role := get[rbacv1.Role](t, b, "Role", "comet-agent")
	if role.Namespace != namespace || !secretsRules(role.Rules) {
		t.Errorf("the agent's Role is in %q and grants Secrets = %t, want %s and true", role.Namespace, secretsRules(role.Rules), namespace)
	}
	rb := get[rbacv1.RoleBinding](t, b, "RoleBinding", "comet-agent")
	if rb.Namespace != namespace || rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != "comet-agent" {
		t.Errorf("the agent's RoleBinding is %+v in %q, want its Role in %s", rb.RoleRef, rb.Namespace, namespace)
	}
	// Whatever the bundle binds with a ClusterRoleBinding must not reach Secrets.
	clusterRoles := map[string]rbacv1.ClusterRole{}
	for _, cr := range all[rbacv1.ClusterRole](t, b, "ClusterRole") {
		clusterRoles[cr.Name] = cr
	}
	for _, crb := range all[rbacv1.ClusterRoleBinding](t, b, "ClusterRoleBinding") {
		if cr, ok := clusterRoles[crb.RoleRef.Name]; ok && secretsRules(cr.Rules) {
			t.Errorf("ClusterRoleBinding %s binds %s, which reaches Secrets", crb.Name, cr.Name)
		}
	}
}

func deployment(t *testing.T, b rendered, name string) *appsv1.Deployment {
	t.Helper()
	return get[appsv1.Deployment](t, b, "Deployment", name)
}

func TestControllerAndAgentRun(t *testing.T) {
	b := render(t, "examples/overlay")
	for _, name := range []string{"comet-controller", "comet-agent"} {
		d := deployment(t, b, name)
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 2 {
			t.Errorf("%s replicas = %v, want 2", name, d.Spec.Replicas)
		}
		if !slices.Contains(d.Spec.Template.Spec.Containers[0].Args, "--leader-elect") {
			t.Errorf("%s runs without --leader-elect", name)
		}
		if d.Spec.Template.Spec.ServiceAccountName != name {
			t.Errorf("%s runs as service account %q", name, d.Spec.Template.Spec.ServiceAccountName)
		}
		// Each service account is bound to its own role.
		bound := false
		for _, rb := range all[rbacv1.RoleBinding](t, b, "RoleBinding") {
			bound = bound || (rb.RoleRef.Name == name && len(rb.Subjects) == 1 && rb.Subjects[0].Name == name)
		}
		if !bound {
			t.Errorf("service account %s has no role binding", name)
		}
	}

	controller := deployment(t, b, "comet-controller").Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{
		"--writer-identity=deployment-repo=",
		"--writer-identity=comet-controller=system:serviceaccount:comet-system:comet-controller",
		"--writer-identity=comet-agent=system:serviceaccount:comet-system:comet-agent",
		"--installation-namespace=" + namespace,
	} {
		if !slices.ContainsFunc(controller, func(a string) bool { return strings.HasPrefix(a, want) }) {
			t.Errorf("the controller has no %s argument", want)
		}
	}

	pdb := get[policyv1.PodDisruptionBudget](t, b, "PodDisruptionBudget", "comet-controller")
	pods := deployment(t, b, "comet-controller").Spec.Template.Labels
	sel, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
	if err != nil || !sel.Matches(labels.Set(pods)) || pdb.Spec.MinAvailable == nil {
		t.Errorf("the controller's disruption budget does not select its pods or sets no minimum: %+v", pdb.Spec)
	}

	agent := deployment(t, b, "comet-agent").Spec.Template.Spec
	if agent.NodeSelector["comet.datumapis.com/management-reach"] != "true" {
		t.Errorf("the agent's node selector = %v, want the management-reach label", agent.NodeSelector)
	}
	if !slices.Contains(agent.Containers[0].Args, "--site=$(COMET_SITE)") {
		t.Errorf("the agent takes no --site from the installer: %v", agent.Containers[0].Args)
	}
	cm := get[corev1.ConfigMap](t, b, "ConfigMap", "comet-install")
	if cm.Data["site"] != "example-site" {
		t.Errorf("the overlay's site = %q, want example-site", cm.Data["site"])
	}
}

func TestProviderIsIsolated(t *testing.T) {
	b := render(t, "examples/overlay")
	d := deployment(t, b, "comet-provider-"+provider)
	spec := d.Spec.Template.Spec
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 2 {
		t.Errorf("provider replicas = %v, want 2", d.Spec.Replicas)
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.ServiceAccountName != "" {
		t.Errorf("the provider may get a service account token: automount %v, account %q", spec.AutomountServiceAccountToken, spec.ServiceAccountName)
	}
	for _, rb := range all[rbacv1.RoleBinding](t, b, "RoleBinding") {
		for _, s := range rb.Subjects {
			if strings.Contains(s.Name, "provider") {
				t.Errorf("RoleBinding %s binds %s", rb.Name, s.Name)
			}
		}
	}
	for _, crb := range all[rbacv1.ClusterRoleBinding](t, b, "ClusterRoleBinding") {
		for _, s := range crb.Subjects {
			if strings.Contains(s.Name, "provider") {
				t.Errorf("ClusterRoleBinding %s binds %s", crb.Name, s.Name)
			}
		}
	}

	cert := get[map[string]any](t, b, "Certificate", "comet-provider-"+provider)
	certSpec, _ := (*cert)["spec"].(map[string]any)
	secret, _ := certSpec["secretName"].(string)
	if dns, _ := certSpec["dnsNames"].([]any); len(dns) != 1 || dns[0] != provider+"."+namespace+".svc" {
		t.Errorf("the serving certificate's names = %v, want %s.%s.svc", dns, provider, namespace)
	}
	if len(spec.Volumes) != 1 || spec.Volumes[0].Secret == nil || spec.Volumes[0].Secret.SecretName != secret {
		t.Errorf("the provider's volumes = %+v, want only its serving certificate %q", spec.Volumes, secret)
	}

	svc := get[corev1.Service](t, b, "Service", provider)
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != providerPort {
		t.Errorf("the provider's Service ports = %+v, want %d", svc.Spec.Ports, providerPort)
	}
	if sel, _ := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: svc.Spec.Selector}); !sel.Matches(labels.Set(d.Spec.Template.Labels)) {
		t.Error("the provider's Service does not select its pods")
	}

	np := get[networkingv1.NetworkPolicy](t, b, "NetworkPolicy", "comet-provider-"+provider)
	if !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) || len(np.Spec.Egress) != 0 {
		t.Errorf("the provider's policy allows egress: %+v", np.Spec)
	}
	if len(np.Spec.Ingress) != 1 || len(np.Spec.Ingress[0].From) != 1 || len(np.Spec.Ingress[0].Ports) != 1 {
		t.Fatalf("the provider's policy ingress = %+v, want the agent on one port", np.Spec.Ingress)
	}
	from, port := np.Spec.Ingress[0].From[0], np.Spec.Ingress[0].Ports[0]
	agentLabels := labels.Set(deployment(t, b, "comet-agent").Spec.Template.Labels)
	if from.PodSelector == nil || from.NamespaceSelector != nil || from.IPBlock != nil {
		t.Errorf("the provider admits %+v, want pods in its namespace", from)
	} else if sel, _ := metav1.LabelSelectorAsSelector(from.PodSelector); !sel.Matches(agentLabels) {
		t.Error("the provider's policy does not admit the agent")
	}
	if port.Port == nil || port.Port.IntValue() != providerPort {
		t.Errorf("the provider admits port %v, want %d", port.Port, providerPort)
	}
	if sel, _ := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector); !sel.Matches(labels.Set(d.Spec.Template.Labels)) {
		t.Error("the provider's policy does not select its pods")
	}
}

// egressPeers describes what the policies that select the agent's pods allow.
type egressPeers struct {
	ipBlocks  map[string][]int // cidr -> ports
	providers []int
	kubeDNS   []int
	anywhere  []int // rules with no destination
}

func portsOf(ps []networkingv1.NetworkPolicyPort) []int {
	var out []int
	for _, p := range ps {
		if p.Port != nil && p.Port.Type == intstr.Int {
			out = append(out, p.Port.IntValue())
		}
	}
	slices.Sort(out)
	return out
}

func agentEgress(t *testing.T, b rendered) egressPeers {
	t.Helper()
	agent := labels.Set(deployment(t, b, "comet-agent").Spec.Template.Labels)
	got := egressPeers{ipBlocks: map[string][]int{}}
	for _, np := range all[networkingv1.NetworkPolicy](t, b, "NetworkPolicy") {
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil || !sel.Matches(agent) {
			continue
		}
		for _, rule := range np.Spec.Egress {
			ports := portsOf(rule.Ports)
			if len(rule.Ports) == 0 {
				t.Errorf("policy %s has an egress rule with no port restriction", np.Name)
			}
			if len(rule.To) == 0 {
				got.anywhere = append(got.anywhere, ports...)
			}
			for _, to := range rule.To {
				switch {
				case to.IPBlock != nil:
					got.ipBlocks[to.IPBlock.CIDR] = append(got.ipBlocks[to.IPBlock.CIDR], ports...)
				case to.PodSelector != nil && to.NamespaceSelector == nil:
					// Providers: the selector must name the provider component only.
					if to.PodSelector.MatchLabels["app.kubernetes.io/component"] != "provider" {
						t.Errorf("policy %s allows egress to pods %+v", np.Name, to.PodSelector)
					}
					got.providers = append(got.providers, ports...)
				case to.NamespaceSelector != nil && to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "kube-system":
					got.kubeDNS = append(got.kubeDNS, ports...)
				default:
					t.Errorf("policy %s allows egress to an unexpected peer %+v", np.Name, to)
				}
			}
		}
	}
	return got
}

func TestAgentEgressIsLimited(t *testing.T) {
	got := agentEgress(t, render(t, "examples/overlay"))
	want := map[string][]int{exampleCIDR: {gnmiPort}, apiServer: {6443}}
	if !maps.EqualFunc(got.ipBlocks, want, slices.Equal[[]int]) {
		t.Errorf("egress by address = %v, want %v (elements on the gNMI port, the API server)", got.ipBlocks, want)
	}
	if !slices.Equal(got.providers, []int{providerPort}) {
		t.Errorf("provider egress ports = %v, want [%d]", got.providers, providerPort)
	}
	if len(got.anywhere) != 0 {
		t.Errorf("a rule with no destination allows ports %v to any address", got.anywhere)
	}
	slices.Sort(got.kubeDNS)
	if !slices.Equal(got.kubeDNS, []int{53, 53}) {
		t.Errorf("name resolution egress ports = %v, want 53 on UDP and TCP", got.kubeDNS)
	}
}

func TestAgentEgressWithoutManagementPrefix(t *testing.T) {
	got := agentEgress(t, render(t, "base"))
	if len(got.ipBlocks) != 0 || len(got.anywhere) != 0 {
		t.Errorf("the base allows egress to addresses (%v) or to any address (%v) before an installer sets them", got.ipBlocks, got.anywhere)
	}
	b := render(t, "base")
	if np := get[networkingv1.NetworkPolicy](t, b, "NetworkPolicy", "default-deny"); len(np.Spec.PodSelector.MatchLabels) != 0 ||
		!slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) || len(np.Spec.Egress) != 0 {
		t.Errorf("the namespace has no default deny: %+v", np.Spec)
	}
}

func TestWebhookIsInstalledSeparately(t *testing.T) {
	core := render(t, "base")
	for _, kind := range []string{"ValidatingWebhookConfiguration", "MutatingWebhookConfiguration"} {
		if n := len(core.of(kind)); n != 0 {
			t.Errorf("the core renders %d %s", n, kind)
		}
	}

	hook := render(t, "webhook-install")
	if len(hook) != 1 || hook[0].GetKind() != "ValidatingWebhookConfiguration" {
		t.Fatalf("the webhook directory renders %d objects, want one ValidatingWebhookConfiguration", len(hook))
	}
	cfg := all[map[string]any](t, hook, "ValidatingWebhookConfiguration")[0]
	get[map[string]any](t, core, "Certificate", "webhook-server-cert") // fails unless the core installs it
	if got := hook[0].GetAnnotations()["cert-manager.io/inject-ca-from"]; got != namespace+"/webhook-server-cert" {
		t.Errorf("CA injection = %q, want the webhook's serving certificate", got)
	}
	svc := get[corev1.Service](t, core, "Service", "webhook-service")
	webhooks, _ := cfg["webhooks"].([]any)
	if len(webhooks) == 0 {
		t.Fatal("the webhook configuration has no webhooks")
	}
	for _, w := range webhooks {
		w := w.(map[string]any)
		cc := w["clientConfig"].(map[string]any)["service"].(map[string]any)
		if cc["name"] != svc.Name || cc["namespace"] != svc.Namespace {
			t.Errorf("webhook %v calls %v/%v, want %s/%s", w["name"], cc["namespace"], cc["name"], svc.Namespace, svc.Name)
		}
		if w["failurePolicy"] != "Fail" {
			t.Errorf("webhook %v failurePolicy = %v", w["name"], w["failurePolicy"])
		}
	}
}

func TestCertificatesUseTheCometIssuer(t *testing.T) {
	for _, dir := range []string{"base", "examples/overlay"} {
		b := render(t, dir)
		issuers := map[string]bool{}
		for _, u := range b.of("ClusterIssuer") {
			issuers[u.GetName()] = true
		}
		for _, u := range b.of("Certificate") {
			name, _, _ := unstructured.NestedString(u.Object, "spec", "issuerRef", "name")
			kind, _, _ := unstructured.NestedString(u.Object, "spec", "issuerRef", "kind")
			if kind != "ClusterIssuer" || !issuers[name] {
				t.Errorf("%s: certificate %s names %s %q, which the bundle does not install", dir, u.GetName(), kind, name)
			}
		}
	}
}

// The agent's role reads every Secret in the installation namespace, so the
// CA's private key must be kept out of it. Any Secret a CA certificate or the
// issuer names must live in another namespace.
func TestCAKeyIsOutsideTheInstallationNamespace(t *testing.T) {
	for _, dir := range []string{"base", "examples/overlay"} {
		b := render(t, dir)
		caSecrets := map[string]bool{}
		cas := 0
		for _, u := range b.of("Certificate") {
			if isCA, _, _ := unstructured.NestedBool(u.Object, "spec", "isCA"); !isCA {
				continue
			}
			cas++
			secret, _, _ := unstructured.NestedString(u.Object, "spec", "secretName")
			caSecrets[secret] = true
			if u.GetNamespace() == namespace {
				t.Errorf("%s: CA certificate %s keeps its key in %s", dir, u.GetName(), namespace)
			}
		}
		if cas == 0 {
			t.Errorf("%s: no CA certificate rendered, so the check proves nothing", dir)
		}
		for _, u := range b.of("ClusterIssuer") {
			if secret, found, _ := unstructured.NestedString(u.Object, "spec", "ca", "secretName"); found && !caSecrets[secret] {
				t.Errorf("%s: issuer %s signs with Secret %q, which no CA certificate creates", dir, u.GetName(), secret)
			}
		}
		// No Certificate in the installation namespace may keep a Secret named
		// like a CA's.
		for _, u := range b.of("Certificate") {
			secret, _, _ := unstructured.NestedString(u.Object, "spec", "secretName")
			if u.GetNamespace() == namespace && caSecrets[secret] {
				t.Errorf("%s: certificate %s writes the CA's Secret name into %s", dir, u.GetName(), namespace)
			}
		}
		if len(b.of("Issuer")) != 0 {
			t.Errorf("%s: a namespaced Issuer would need its CA Secret in %s", dir, namespace)
		}
	}
}

// The five component images the release builds.
var componentImages = []string{
	"ghcr.io/datum-cloud/comet-controller",
	"ghcr.io/datum-cloud/comet-agent",
	"ghcr.io/datum-cloud/comet-galactic",
	"ghcr.io/datum-cloud/comet-inventory-fleet",
	"ghcr.io/datum-cloud/comet-provider-reference",
}

func TestImagesAreComponentImages(t *testing.T) {
	for _, dir := range []string{"base", "provider", "examples/overlay"} {
		b := render(t, dir)
		for _, d := range all[appsv1.Deployment](t, b, "Deployment") {
			for _, c := range d.Spec.Template.Spec.Containers {
				name, _, _ := strings.Cut(c.Image, ":")
				if !slices.Contains(componentImages, name) {
					t.Errorf("%s: Deployment %s runs %q, which is not a component image", dir, d.Name, c.Image)
				}
				if !strings.Contains(c.Image, ":") {
					t.Errorf("%s: Deployment %s image %q has no tag", dir, d.Name, c.Image)
				}
			}
		}
	}
}

// ingressTo returns the ports admitted to pods with the labels, by the
// namespace the traffic comes from, and the rules that name no namespace.
func ingressTo(t *testing.T, b rendered, podLabels map[string]string) (byNamespace map[string][]int, other []networkingv1.NetworkPolicyIngressRule) {
	t.Helper()
	byNamespace = map[string][]int{}
	for _, np := range all[networkingv1.NetworkPolicy](t, b, "NetworkPolicy") {
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil || !sel.Matches(labels.Set(podLabels)) {
			continue
		}
		for _, rule := range np.Spec.Ingress {
			named := false
			for _, from := range rule.From {
				if from.NamespaceSelector != nil && from.PodSelector == nil && from.IPBlock == nil {
					ns := from.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
					byNamespace[ns] = append(byNamespace[ns], portsOf(rule.Ports)...)
					named = true
				}
			}
			if !named {
				other = append(other, rule)
			}
		}
	}
	return byNamespace, other
}

func TestMetricsCanBeScraped(t *testing.T) {
	const metricsPort = 8080
	for _, name := range []string{"comet-controller", "comet-agent"} {
		// With a monitoring namespace set, only that namespace reaches the port.
		b := render(t, "examples/overlay")
		pod := deployment(t, b, name).Spec.Template.Labels
		byNS, other := ingressTo(t, b, pod)
		if got := byNS["monitoring"]; !slices.Equal(got, []int{metricsPort}) {
			t.Errorf("%s: the monitoring namespace reaches ports %v, want [%d]", name, got, metricsPort)
		}
		for _, rule := range other {
			if slices.Contains(portsOf(rule.Ports), metricsPort) {
				t.Errorf("%s: a rule that names no namespace admits the metrics port: %+v", name, rule)
			}
		}
		if len(byNS) != 1 {
			t.Errorf("%s: namespaces admitted = %v, want only monitoring", name, byNS)
		}

		// Before an installer sets one, nobody does.
		base := render(t, "base")
		byNS, other = ingressTo(t, base, deployment(t, base, name).Spec.Template.Labels)
		if len(byNS) != 0 {
			t.Errorf("%s: the base admits namespaces %v before an installer sets one", name, byNS)
		}
		for _, rule := range other {
			if slices.Contains(portsOf(rule.Ports), metricsPort) {
				t.Errorf("%s: the base admits the metrics port: %+v", name, rule)
			}
		}
		// The metrics port is the one the component serves.
		args := deployment(t, base, name).Spec.Template.Spec.Containers[0].Args
		if !slices.Contains(args, "--metrics-bind-address=:8080") {
			t.Errorf("%s does not serve metrics on :%d: %v", name, metricsPort, args)
		}
	}
}

func TestProviderHasProbes(t *testing.T) {
	c := deployment(t, render(t, "examples/overlay"), "comet-provider-"+provider).Spec.Template.Spec.Containers[0]
	for name, probe := range map[string]*corev1.Probe{"readiness": c.ReadinessProbe, "liveness": c.LivenessProbe} {
		if probe == nil || probe.TCPSocket == nil {
			t.Errorf("the provider has no %s probe on its port: %+v", name, probe)
			continue
		}
		if got := probe.TCPSocket.Port; got.Type != intstr.String || got.StrVal != c.Ports[0].Name {
			t.Errorf("the %s probe checks %v, want the provider port %q", name, got, c.Ports[0].Name)
		}
	}
}

func TestCertificatesSetTheirLifetimes(t *testing.T) {
	for _, dir := range []string{"base", "examples/overlay"} {
		for _, u := range render(t, dir).of("Certificate") {
			duration, _, _ := unstructured.NestedString(u.Object, "spec", "duration")
			renewBefore, _, _ := unstructured.NestedString(u.Object, "spec", "renewBefore")
			d, err1 := time.ParseDuration(duration)
			r, err2 := time.ParseDuration(renewBefore)
			if err1 != nil || err2 != nil || d <= 0 || r <= 0 || r >= d {
				t.Errorf("%s: certificate %s has duration %q and renewBefore %q, want both set and renewBefore shorter", dir, u.GetName(), duration, renewBefore)
				continue
			}
			isCA, _, _ := unstructured.NestedBool(u.Object, "spec", "isCA")
			if isCA && d < 5*365*24*time.Hour {
				t.Errorf("%s: the CA lasts %s, want years", dir, d)
			}
			if !isCA && d > 100*24*time.Hour {
				t.Errorf("%s: leaf %s lasts %s, want a short life", dir, u.GetName(), d)
			}
		}
	}
}
