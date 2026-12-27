// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	galacticName = "comet-galactic"
	fleetName    = "comet-inventory-fleet"
	// centralName is the account and role of the central part, apart from the site part's.
	centralName      = "comet-inventory-fleet-central"
	centralNamespace = "comet-fleet-sync"

	galacticIdentity = "--writer-identity=comet-galactic=system:serviceaccount:comet-system:comet-galactic"
	fleetIdentity    = "--writer-identity=fleet-sync=system:serviceaccount:comet-system:comet-inventory-fleet"
)

// hasDeployment reports whether the render holds a Deployment of the name.
func hasDeployment(b rendered, name string) bool {
	for _, u := range b.of("Deployment") {
		if u.GetName() == name {
			return true
		}
	}
	return false
}

// controllerArgs returns the controller container's arguments.
func controllerArgs(t *testing.T, b rendered) []string {
	t.Helper()
	return deployment(t, b, "comet-controller").Spec.Template.Spec.Containers[0].Args
}

func hasArgPrefix(args []string, prefix string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, prefix) })
}

// requireRunning checks what every comet Deployment promises: 2 replicas,
// leader election, a component image, a metrics port and probes on a health
// port, and a service account of its own name.
func requireRunning(t *testing.T, d *appsv1.Deployment, account string) {
	t.Helper()
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 2 {
		t.Errorf("%s replicas = %v, want 2", d.Name, d.Spec.Replicas)
	}
	spec := d.Spec.Template.Spec
	if len(spec.Containers) != 1 {
		t.Fatalf("%s has %d containers, want 1", d.Name, len(spec.Containers))
	}
	c := spec.Containers[0]
	if !slices.Contains(c.Args, "--leader-elect") {
		t.Errorf("%s runs without --leader-elect: %v", d.Name, c.Args)
	}
	if !slices.Contains(c.Args, "--metrics-bind-address=:8080") {
		t.Errorf("%s does not serve metrics on :8080: %v", d.Name, c.Args)
	}
	if spec.ServiceAccountName != account {
		t.Errorf("%s runs as service account %q, want %q", d.Name, spec.ServiceAccountName, account)
	}
	name, _, _ := strings.Cut(c.Image, ":")
	if !slices.Contains(componentImages, name) || !strings.Contains(c.Image, ":") {
		t.Errorf("%s runs %q, want a tagged component image", d.Name, c.Image)
	}
	for probeName, probe := range map[string]*corev1.Probe{"liveness": c.LivenessProbe, "readiness": c.ReadinessProbe} {
		if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Port.StrVal != "health" {
			t.Errorf("%s has no %s probe on its health port: %+v", d.Name, probeName, probe)
		}
	}
	ports := map[string]int32{}
	for _, p := range c.Ports {
		ports[p.Name] = p.ContainerPort
	}
	if ports["metrics"] != 8080 || ports["health"] != 8081 {
		t.Errorf("%s ports = %v, want metrics 8080 and health 8081", d.Name, ports)
	}
	if sc := c.SecurityContext; sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Errorf("%s does not drop privileges: %+v", d.Name, sc)
	}
}

// TestOptionalComponentsAreAbsentByDefault: with neither component selected,
// the bundle holds no workload for either, no identity for their writers, and
// no access, policy or monitor for them.
func TestOptionalComponentsAreAbsentByDefault(t *testing.T) {
	for _, dir := range []string{"base", "examples/overlay", "provider", "monitoring"} {
		b := render(t, dir)
		for _, name := range []string{galacticName, fleetName} {
			if hasDeployment(b, name) {
				t.Errorf("config/%s renders the Deployment %s", dir, name)
			}
		}
		for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding", "PodMonitor", "PrometheusRule"} {
			for _, u := range b.of(kind) {
				if strings.Contains(u.GetName(), "galactic") || strings.Contains(u.GetName(), "inventory-fleet") {
					t.Errorf("config/%s renders %s %s", dir, kind, u.GetName())
				}
			}
		}
	}

	for _, dir := range []string{"base", "examples/overlay"} {
		args := controllerArgs(t, render(t, dir))
		for _, prefix := range []string{"--writer-identity=comet-galactic=", "--writer-identity=fleet-sync=", "--site"} {
			if hasArgPrefix(args, prefix) {
				t.Errorf("config/%s: the controller has an optional argument %s: %v", dir, prefix, args)
			}
		}
		// Only the three writers of the core are set.
		var writers int
		for _, a := range args {
			if strings.HasPrefix(a, "--writer-identity=") {
				writers++
			}
		}
		if writers != 3 {
			t.Errorf("config/%s: the controller has %d writer identities, want 3 (deployment-repo, comet-controller, comet-agent)", dir, writers)
		}
	}
	if len(render(t, "monitoring").of("PodMonitor")) != 2 {
		t.Error("config/monitoring renders other than the controller's and the agent's PodMonitors")
	}
}

// TestSelectingNothingRendersTheCore: a component that is not listed changes
// nothing, so the overlay renders as it does without any.
func TestSelectingNothingRendersTheCore(t *testing.T) {
	plain, empty := render(t, "examples/overlay"), renderWith(t)
	if len(plain) != len(empty) {
		t.Errorf("the overlay renders %d objects, and %d through renderWith with no component", len(plain), len(empty))
	}
}

func TestGalacticModule(t *testing.T) {
	b := renderWith(t, "galactic")
	d := deployment(t, b, galacticName)
	requireRunning(t, d, galacticName)
	if !slices.Contains(d.Spec.Template.Spec.Containers[0].Args, "--installation-namespace="+namespace) {
		t.Errorf("the module does not name the installation namespace: %v", d.Spec.Template.Spec.Containers[0].Args)
	}

	// Bound to the roles generated for it, and to nothing else.
	cr := get[rbacv1.ClusterRole](t, b, "ClusterRole", galacticName)
	role := get[rbacv1.Role](t, b, "Role", galacticName)
	crb := get[rbacv1.ClusterRoleBinding](t, b, "ClusterRoleBinding", galacticName)
	rb := get[rbacv1.RoleBinding](t, b, "RoleBinding", galacticName)
	subject := rbacv1.Subject{Kind: "ServiceAccount", Name: galacticName, Namespace: namespace}
	if crb.RoleRef.Kind != "ClusterRole" || crb.RoleRef.Name != cr.Name || !slices.Equal(crb.Subjects, []rbacv1.Subject{subject}) {
		t.Errorf("the ClusterRoleBinding is %+v for %+v, want the module's ClusterRole for %+v", crb.RoleRef, crb.Subjects, subject)
	}
	if rb.Namespace != namespace || rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != role.Name || !slices.Equal(rb.Subjects, []rbacv1.Subject{subject}) {
		t.Errorf("the RoleBinding is %+v for %+v, want the module's Role for %+v", rb.RoleRef, rb.Subjects, subject)
	}
	if secretsRules(cr.Rules) || secretsRules(role.Rules) {
		t.Error("the module's roles reach Secrets")
	}
	for _, binding := range all[rbacv1.RoleBinding](t, b, "RoleBinding") {
		if binding.Name != galacticName && slices.ContainsFunc(binding.Subjects, func(s rbacv1.Subject) bool { return s.Name == galacticName }) {
			t.Errorf("RoleBinding %s binds the module's service account", binding.Name)
		}
	}

	// Its writer identity is on the controller, and no other optional one is.
	args := controllerArgs(t, b)
	if !slices.Contains(args, galacticIdentity) {
		t.Errorf("the controller lacks %s: %v", galacticIdentity, args)
	}
	if hasArgPrefix(args, "--writer-identity=fleet-sync=") {
		t.Error("selecting the Galactic module sets the fleet-sync writer")
	}
	if hasDeployment(b, fleetName) {
		t.Error("selecting the Galactic module renders the Fleet sync")
	}
	// Everything the core had it still has.
	core := controllerArgs(t, render(t, "examples/overlay"))
	for _, a := range core {
		if !slices.Contains(args, a) {
			t.Errorf("the controller lost the argument %s", a)
		}
	}
}

// TestGalacticNetwork: default deny means the module needs its own openings,
// the same ones the controller and the agent have and set in the same places.
func TestGalacticNetwork(t *testing.T) {
	b := renderWith(t, "galactic")
	pods := labels.Set(deployment(t, b, galacticName).Spec.Template.Labels)

	egress := egressTo(t, b, pods)
	want := map[string][]int{apiServer: {6443}}
	if len(egress.ipBlocks) != len(want) || !slices.Equal(egress.ipBlocks[apiServer], []int{6443}) {
		t.Errorf("the module may reach %v, want only the API server %v", egress.ipBlocks, want)
	}
	slices.Sort(egress.kubeDNS)
	if !slices.Equal(egress.kubeDNS, []int{53, 53}) || len(egress.anywhere) != 0 || len(egress.pods) != 0 {
		t.Errorf("the module's other egress: DNS %v, anywhere %v, pods %v", egress.kubeDNS, egress.anywhere, egress.pods)
	}

	byNS, other := ingressTo(t, b, pods)
	if !slices.Equal(byNS["monitoring"], []int{8080}) || len(byNS) != 1 {
		t.Errorf("the module admits %v, want only the monitoring namespace on 8080", byNS)
	}
	for _, rule := range other {
		t.Errorf("the module admits a rule that names no namespace: %+v", rule)
	}

	// Before an installer sets an address, nothing is open.
	bare := egressTo(t, render(t, "base"), pods)
	if len(bare.ipBlocks) != 0 {
		t.Errorf("the base opens addresses %v", bare.ipBlocks)
	}
}

func TestFleetSyncSitePart(t *testing.T) {
	b := renderWith(t, "fleet-sync-site")

	// The site part has no workload; the sync runs centrally.
	if hasDeployment(b, fleetName) {
		t.Error("the site part renders the sync's Deployment")
	}

	role := get[rbacv1.Role](t, b, "Role", fleetName)
	if role.Namespace != namespace {
		t.Errorf("the sync's Role is in %q, want %q", role.Namespace, namespace)
	}
	granted := map[string][]string{}
	for _, r := range role.Rules {
		if !slices.Equal(r.APIGroups, []string{"comet.datumapis.com"}) {
			t.Errorf("the sync's Role has a rule for groups %v, want comet.datumapis.com only", r.APIGroups)
		}
		for _, res := range r.Resources {
			granted[res] = append(granted[res], r.Verbs...)
		}
	}
	if len(granted) != 2 || granted["networkelements"] == nil || granted["networkelements/status"] == nil {
		t.Errorf("the sync's Role reaches %v, want networkelements and networkelements/status only", granted)
	}
	if secretsRules(role.Rules) {
		t.Error("the sync's Role reaches Secrets")
	}
	for resource, verbs := range granted {
		for _, verb := range verbs {
			if verb == "*" || verb == "delete" || verb == "deletecollection" || verb == "patch" {
				t.Errorf("the sync's Role allows %s on %s, which the sync does not use", verb, resource)
			}
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(granted["networkelements/status"])), []string{"update"}) {
		t.Errorf("verbs on the status = %v, want update", granted["networkelements/status"])
	}
	// The sync is in no ClusterRoleBinding, and its one RoleBinding is this Role.
	subject := rbacv1.Subject{Kind: "ServiceAccount", Name: fleetName, Namespace: namespace}
	for _, crb := range all[rbacv1.ClusterRoleBinding](t, b, "ClusterRoleBinding") {
		if slices.Contains(crb.Subjects, subject) {
			t.Errorf("ClusterRoleBinding %s binds the sync", crb.Name)
		}
	}
	bound := 0
	for _, rb := range all[rbacv1.RoleBinding](t, b, "RoleBinding") {
		if slices.Contains(rb.Subjects, subject) {
			bound++
			if rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != role.Name || rb.Namespace != namespace {
				t.Errorf("RoleBinding %s binds the sync to %+v", rb.Name, rb.RoleRef)
			}
		}
	}
	if bound != 1 {
		t.Errorf("the sync's service account has %d RoleBindings, want 1", bound)
	}
	get[corev1.ServiceAccount](t, b, "ServiceAccount", fleetName)

	// The controller knows the identity and the site.
	args := controllerArgs(t, b)
	for _, want := range []string{fleetIdentity, "--site=$(COMET_SITE)"} {
		if !slices.Contains(args, want) {
			t.Errorf("the controller lacks %s: %v", want, args)
		}
	}
	if hasArgPrefix(args, "--writer-identity=comet-galactic=") {
		t.Error("selecting the Fleet sync sets the comet-galactic writer")
	}
	var site *corev1.EnvVarSource
	for _, e := range deployment(t, b, "comet-controller").Spec.Template.Spec.Containers[0].Env {
		if e.Name == "COMET_SITE" {
			site = e.ValueFrom
		}
	}
	if site == nil || site.ConfigMapKeyRef == nil || site.ConfigMapKeyRef.Name != "comet-install" || site.ConfigMapKeyRef.Key != "site" {
		t.Errorf("the controller's COMET_SITE comes from %+v, want key site of comet-install, the one the agent reads", site)
	}
	if cm := get[corev1.ConfigMap](t, b, "ConfigMap", "comet-install"); cm.Data["site"] != "example-site" {
		t.Errorf("the site is %q", cm.Data["site"])
	}
	core := controllerArgs(t, render(t, "examples/overlay"))
	for _, a := range core {
		if !slices.Contains(args, a) {
			t.Errorf("the controller lost the argument %s", a)
		}
	}
	// The username on the controller is the service account the part creates.
	if !strings.HasSuffix(fleetIdentity, ":"+namespace+":"+fleetName) {
		t.Error("the identity names another account than the one the part creates")
	}
}

func TestBothComponentsTogether(t *testing.T) {
	b := renderWith(t, "galactic", "fleet-sync-site")
	args := controllerArgs(t, b)
	for _, want := range []string{galacticIdentity, fleetIdentity, "--site=$(COMET_SITE)"} {
		if n := strings.Count(strings.Join(args, "\n"), want); n != 1 {
			t.Errorf("the controller has %s %d times: %v", want, n, args)
		}
	}
}

// TestCentralAndSitePartsShareACluster: a cluster that is both the central
// cluster and a site holds both parts, so nothing they render may collide.
func TestCentralAndSitePartsShareACluster(t *testing.T) {
	site := renderWith(t, "fleet-sync-site")
	central := render(t, "fleet-sync")
	seen := map[string]bool{}
	for _, u := range site {
		seen[u.GetKind()+"/"+u.GetNamespace()+"/"+u.GetName()] = true
	}
	for _, u := range central {
		if id := u.GetKind() + "/" + u.GetNamespace() + "/" + u.GetName(); seen[id] {
			t.Errorf("the central part and the site part both render %s", id)
		}
	}
}

func TestFleetSyncCentral(t *testing.T) {
	b := render(t, "fleet-sync")
	d := deployment(t, b, fleetName)
	requireRunning(t, d, centralName)

	// The arguments name files, and every file is in a mounted volume.
	spec := d.Spec.Template.Spec
	c := spec.Containers[0]
	mounts := map[string]string{}
	for _, m := range c.VolumeMounts {
		if !m.ReadOnly {
			t.Errorf("mount %s is writable", m.Name)
		}
		mounts[m.Name] = m.MountPath
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range spec.Volumes {
		volumes[v.Name] = v
	}
	for flag, volume := range map[string]string{
		"--fleet-kubeconfig=": "credentials",
		"--clusters-file=":    "config",
		"--platforms-file=":   "config",
	} {
		var value string
		for _, a := range c.Args {
			if strings.HasPrefix(a, flag) {
				value = strings.TrimPrefix(a, flag)
			}
		}
		if value == "" || mounts[volume] == "" || !strings.HasPrefix(value, mounts[volume]+"/") {
			t.Errorf("%s names %q, want a file under the %s mount %q", flag, value, volume, mounts[volume])
		}
	}
	if !slices.Contains(c.Args, "--installation-namespace="+namespace) || !slices.Contains(c.Args, "--fleet-namespace=$(FLEET_NAMESPACE)") {
		t.Errorf("the sync's namespaces are not set: %v", c.Args)
	}
	if v := volumes["credentials"]; v.Secret == nil || v.Secret.SecretName != "comet-inventory-fleet-credentials" {
		t.Errorf("the credentials volume is %+v, want the Secret the installer supplies", v)
	}
	if v := volumes["config"]; v.ConfigMap == nil || v.ConfigMap.Name != "comet-inventory-fleet" {
		t.Errorf("the config volume is %+v", v)
	}
	// The bundle must not carry the credentials itself.
	if n := len(b.of("Secret")); n != 0 {
		t.Errorf("the central part renders %d Secrets; the installer supplies them", n)
	}
	cm := get[corev1.ConfigMap](t, b, "ConfigMap", "comet-inventory-fleet")
	for _, key := range []string{"clusters.yaml", "platforms.yaml"} {
		if cm.Data[key] == "" {
			t.Errorf("the ConfigMap has no %s", key)
		}
	}
	// The namespace is empty, so the sync refuses to start until it is set; a
	// placeholder text would pass the sync's own check.
	if v, ok := cm.Data["fleet-namespace"]; !ok || v != "" {
		t.Errorf("the ConfigMap's fleet-namespace = %q (present %t), want present and empty", v, ok)
	}

	// Its only access in the central cluster is its election.
	role := get[rbacv1.Role](t, b, "Role", centralName)
	for _, r := range role.Rules {
		for _, res := range r.Resources {
			if res != "leases" && res != "events" {
				t.Errorf("the central Role reaches %s", res)
			}
		}
	}
	if secretsRules(role.Rules) || len(b.of("ClusterRole")) != 0 || len(b.of("ClusterRoleBinding")) != 0 {
		t.Error("the central part grants Secrets or cluster-wide access")
	}
	rb := get[rbacv1.RoleBinding](t, b, "RoleBinding", centralName)
	if rb.RoleRef.Name != role.Name || !slices.Equal(rb.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: centralName, Namespace: centralNamespace}}) {
		t.Errorf("the RoleBinding is %+v for %+v", rb.RoleRef, rb.Subjects)
	}
}

// TestFleetSyncCentralNetwork: the sync's pods are denied everything except
// name resolution until the installer opens the API servers and the metrics
// collector.
func TestFleetSyncCentralNetwork(t *testing.T) {
	b := render(t, "fleet-sync")
	pods := labels.Set(deployment(t, b, fleetName).Spec.Template.Labels)
	np := get[networkingv1.NetworkPolicy](t, b, "NetworkPolicy", fleetName)
	if sel, _ := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector); !sel.Matches(pods) {
		t.Fatal("the policy does not select the sync's pods")
	}
	if !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) || !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) {
		t.Errorf("policy types = %v, want both", np.Spec.PolicyTypes)
	}
	if len(np.Spec.Ingress) != 0 {
		t.Errorf("the policy admits %+v before an installer adds the metrics collector", np.Spec.Ingress)
	}
	egress := egressTo(t, b, pods)
	slices.Sort(egress.kubeDNS)
	if !slices.Equal(egress.kubeDNS, []int{53, 53}) || len(egress.ipBlocks) != 0 || len(egress.anywhere) != 0 || len(egress.pods) != 0 {
		t.Errorf("egress: DNS %v, addresses %v, anywhere %v, pods %v; want DNS only", egress.kubeDNS, egress.ipBlocks, egress.anywhere, egress.pods)
	}
}

// egressSet is what the policies that select some pods allow them to reach.
type egressSet struct {
	ipBlocks map[string][]int
	kubeDNS  []int
	pods     []int
	anywhere []int
}

func egressTo(t *testing.T, b rendered, podLabels labels.Set) egressSet {
	t.Helper()
	got := egressSet{ipBlocks: map[string][]int{}}
	for _, np := range all[networkingv1.NetworkPolicy](t, b, "NetworkPolicy") {
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil || !sel.Matches(podLabels) {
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
				case to.NamespaceSelector != nil && to.PodSelector == nil &&
					to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "kube-system":
					got.kubeDNS = append(got.kubeDNS, ports...)
				default:
					got.pods = append(got.pods, ports...)
				}
			}
		}
	}
	return got
}

// TestOptionalComponentImages: every Deployment the optional parts add runs a
// component image the release builds and pins.
func TestOptionalComponentImages(t *testing.T) {
	for name, b := range map[string]rendered{
		"galactic":   renderWith(t, "galactic"),
		"fleet-sync": render(t, "fleet-sync"),
	} {
		var found bool
		for _, d := range all[appsv1.Deployment](t, b, "Deployment") {
			if d.Name != galacticName && d.Name != fleetName {
				continue
			}
			found = true
			image, _, _ := strings.Cut(d.Spec.Template.Spec.Containers[0].Image, ":")
			if want := "ghcr.io/datum-cloud/" + d.Name; image != want {
				t.Errorf("%s: %s runs %q, want %s", name, d.Name, image, want)
			}
		}
		if !found {
			t.Errorf("%s renders no optional Deployment", name)
		}
	}
}

// monitorFor checks that the PodMonitor of the name selects the Deployment's
// pods, no other Deployment's, and scrapes the container port it names metrics.
func monitorFor(t *testing.T, monitors rendered, name string, d *appsv1.Deployment, others ...*appsv1.Deployment) {
	t.Helper()
	m := monitorOf(t, monitors, name)
	if m.GetNamespace() != d.Namespace {
		t.Errorf("%s is in namespace %q", name, m.GetNamespace())
	}
	ns, _, _ := unstructured.NestedStringSlice(m.Object, "spec", "namespaceSelector", "matchNames")
	if len(ns) != 1 || ns[0] != d.Namespace {
		t.Errorf("%s: namespaceSelector.matchNames = %v, want [%s]", name, ns, d.Namespace)
	}
	match, found, err := unstructured.NestedStringMap(m.Object, "spec", "selector", "matchLabels")
	if err != nil || !found || len(match) == 0 {
		t.Fatalf("%s: no selector.matchLabels (%v)", name, err)
	}
	selector := labels.SelectorFromSet(match)
	if !selector.Matches(labels.Set(d.Spec.Template.Labels)) {
		t.Errorf("%s: selector %v does not match the pods of %s, labeled %v", name, match, d.Name, d.Spec.Template.Labels)
	}
	for _, other := range others {
		if selector.Matches(labels.Set(other.Spec.Template.Labels)) {
			t.Errorf("%s: selector %v also matches the pods of %s", name, match, other.Name)
		}
	}
	port, _ := endpointOf(t, m)["port"].(string)
	var containerPort int32
	for _, p := range d.Spec.Template.Spec.Containers[0].Ports {
		if p.Name == port {
			containerPort = p.ContainerPort
		}
	}
	if port != "metrics" || containerPort != 8080 {
		t.Errorf("%s: scrapes port %q (container port %d), want the one named metrics on 8080", name, port, containerPort)
	}
}

func TestOptionalMonitors(t *testing.T) {
	core := renderWith(t, "galactic")
	controller, agent := deployment(t, core, "comet-controller"), deployment(t, core, "comet-agent")

	galactic := render(t, "monitoring/galactic")
	if n := len(galactic.of("PodMonitor")); n != 1 || len(galactic) != 1 {
		t.Fatalf("monitoring/galactic renders %d objects, want one PodMonitor", len(galactic))
	}
	monitorFor(t, galactic, galacticName, deployment(t, core, galacticName), controller, agent)

	fleet := render(t, "monitoring/fleet-sync")
	if n := len(fleet.of("PodMonitor")); n != 1 {
		t.Fatalf("monitoring/fleet-sync renders %d PodMonitors, want 1", n)
	}
	sync := deployment(t, render(t, "fleet-sync"), fleetName)
	monitorFor(t, fleet, fleetName, sync, controller, agent, deployment(t, core, galacticName))
}

func TestStaleInventoryAlertRenders(t *testing.T) {
	rules := render(t, "monitoring/fleet-sync").of("PrometheusRule")
	if len(rules) != 1 {
		t.Fatalf("monitoring/fleet-sync renders %d PrometheusRules, want 1", len(rules))
	}
	groups, _, _ := unstructured.NestedSlice(rules[0].Object, "spec", "groups")
	var expr string
	for _, g := range groups {
		rs, _ := g.(map[string]any)["rules"].([]any)
		for _, r := range rs {
			rule, _ := r.(map[string]any)
			if rule["alert"] == "CometInventoryStale" {
				expr, _ = rule["expr"].(string)
			}
		}
	}
	if !strings.Contains(expr, "comet_inventory_fleet_seconds_since_last_sync") {
		t.Errorf("CometInventoryStale reads %q, want the sync's series", expr)
	}
	// The core's rule file does not carry it, so an installation without the sync has no such alert.
	for _, u := range render(t, "monitoring").of("PrometheusRule") {
		groups, _, _ := unstructured.NestedSlice(u.Object, "spec", "groups")
		for _, g := range groups {
			rs, _ := g.(map[string]any)["rules"].([]any)
			for _, r := range rs {
				if rule, _ := r.(map[string]any); rule["alert"] == "CometInventoryStale" {
					t.Error("config/monitoring carries the stale-inventory alert")
				}
			}
		}
	}
}
