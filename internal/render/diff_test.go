// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package render

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// diffOf renders a request and compares it with config.
func diffOf(t *testing.T, p *provider, in Input, config ...*gpb.Update) (*Difference, error) {
	t.Helper()

	return Diff(t.Context(), p, in, mustRender(t, p, in), config)
}

func mustDiff(t *testing.T, p *provider, in Input, config ...*gpb.Update) *Difference {
	t.Helper()
	d, err := diffOf(t, p, in, config...)
	if err != nil {
		t.Fatal(err)
	}

	return d
}

func setting(updates ...*gpb.Update) *provider { return compiles(&gpb.SetRequest{Replace: updates}) }

func TestDiffText(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	// The provider drops defaults and splits by its schema. Policy statements
	// keep their order.
	in := input(t,
		ethernetPort("eth1", `,"mtu":9000,"adminState":"Up"`),
		cometv1alpha1.RevisionResource{APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "VLAN", Name: "leaf1-10", Spec: raw(`{"networkElementRef":{"name":"leaf1"},"vlanID":10,"name":"servers"}`)},
	)
	d := mustDiff(t, &provider{}, in,
		replace(eth1, `{"name":"eth1","config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd","enabled":false,"mtu":1500,"description":"by hand"}}`))
	want := `- ` + eth1 + `/config/description: (value withheld)
- ` + eth1 + `/config/enabled: (value withheld)
~ ` + eth1 + `/config/mtu: 1500 -> 9000
+ /network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]/config/name: "servers"
+ /network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]/config/vlan-id: 10
+ /network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]/vlan-id: 10
`
	if d.Text != want {
		t.Errorf("diff =\n%swant\n%s", d.Text, want)
	}
	if d.Truncated {
		t.Error("the diff is marked as cut short")
	}
	if first := (cometv1alpha1.StagedPath{Path: "/network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]/config/vlan-id", Class: cometv1alpha1.ChangeClassDisruptive}); len(d.Paths) != 6 || d.Paths[0] != first {
		t.Errorf("paths = %v, want 6 that start with %v", d.Paths, first)
	}

	t.Run("a default that the request sets", func(t *testing.T) {
		p := setting(replace(eth1, `{"config":{"enabled":true}}`))
		p.normalize = nil
		d := mustDiff(t, p, input(t), replace(eth1, `{"config":{"enabled":false}}`))
		if want := "~ " + eth1 + "/config/enabled: false -> true\n"; d.Text != want {
			t.Errorf("diff = %q, want %q", d.Text, want)
		}
	})
}

// A port that intent does not name matches the element's, although the
// declared config cannot hold the port's name.
func TestDiffUnusedPort(t *testing.T) {
	const eth2 = "/interfaces/interface[name=eth2]"
	in := input(t)
	in.Interfaces = append(in.Interfaces, ethernetInterface("eth2"))
	if d := mustDiff(t, &provider{}, in, replace(eth2, `{"name":"eth2","config":{"name":"eth2","type":"iana-if-type:ethernetCsmacd","enabled":false}}`)); d.Class != cometv1alpha1.ChangeClassNoChange || d.Text != "" {
		t.Errorf("difference = %+v, want none", d)
	}
	if d := mustDiff(t, &provider{}, in, replace(eth2, `{"name":"eth2","config":{"name":"eth3","type":"iana-if-type:ethernetCsmacd","enabled":false}}`)); d.Class == cometv1alpha1.ChangeClassNoChange {
		t.Error("another name in the port's config shows no difference")
	}
}

// A leaf that repeats its list entry's key is no difference, and any other
// value there is one.
func TestDiffRepeatedKey(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	in := owning(t, "/interfaces/interface[name=*]")
	p := setting(replace(eth1+"/config", `{"mtu":1500}`))
	for value, want := range map[string]string{
		"eth1": "",
		"eth2": "- " + eth1 + "/config/name: (value withheld)\n",
	} {
		d := mustDiff(t, p, in, replace(eth1+"/config", `{"mtu":1500,"name":"`+value+`"}`))
		if d.Text != want || (d.Class == cometv1alpha1.ChangeClassNoChange) != (want == "") {
			t.Errorf("with name %s: class %s and diff %q, want %q", value, d.Class, d.Text, want)
		}
	}
	// An entry that only one side has is a difference, even with nothing but
	// its key.
	in = owning(t, "/lists")
	d := mustDiff(t, setting(replace("/lists", `{}`)), in, replace("/lists/list[id=1]/id", `1`))
	if want := "- /lists/list[id=(value withheld)]/id: (value withheld)\n"; !strings.Contains(d.Text, want) || d.Class == cometv1alpha1.ChangeClassNoChange {
		t.Errorf("class %s and diff %q, want it to contain %q", d.Class, d.Text, want)
	}
}

func TestDiffOrder(t *testing.T) {
	const path = "/routing-policy/policy-definitions"
	statement := func(name string) string { return fmt.Sprintf(`{"name":%q,"config":{"name":%q}}`, name, name) }
	in := owning(t, path)
	d := mustDiff(t, setting(replace(path, `{"statement":[`+statement("a")+`,`+statement("b")+`]}`)), in,
		replace(path, `{"statement":[`+statement("b")+`,`+statement("a")+`]}`))
	if want := path + `/statement[#=1]/config/name: "b" -> "a"`; !strings.Contains(d.Text, want) {
		t.Errorf("diff =\n%swant it to contain %s", d.Text, want)
	}
	if want := []cometv1alpha1.StagedPath{{Path: path + "/statement", Class: cometv1alpha1.ChangeClassNonDisruptive}}; !slices.Equal(d.Paths, want) {
		t.Errorf("paths = %v, want %v", d.Paths, want)
	}
}

func TestDiffClass(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	in := owning(t, "/interfaces/interface[name=*]", "/other", "/lists")
	in.Platform.Status.Declaration.ChangeClasses = append(in.Platform.Status.Declaration.ChangeClasses,
		cometv1alpha1.PlatformChangeClassRule{Path: "/lists/list[id=*]", Class: cometv1alpha1.PlatformChangeClassSessionReset},
		cometv1alpha1.PlatformChangeClassRule{Path: "/lists", Class: cometv1alpha1.PlatformChangeClassNonDisruptive},
		cometv1alpha1.PlatformChangeClassRule{Path: "/interfaces/interface[name=eth1]/config/description", Class: cometv1alpha1.PlatformChangeClassSessionReset},
	)
	for name, tc := range map[string]struct {
		rendered, config *gpb.Update
		want             cometv1alpha1.ChangeClass
	}{
		"none":                   {replace(eth1+"/config", `{"mtu":1500}`), replace(eth1+"/config", `{"mtu":1500}`), cometv1alpha1.ChangeClassNoChange},
		"the longest rule":       {replace(eth1+"/config", `{"mtu":9000}`), replace(eth1+"/config", `{"mtu":1500}`), cometv1alpha1.ChangeClassInterfaceFlap},
		"a short rule":           {replace(eth1+"/config", `{"tpid":1}`), replace(eth1+"/config", `{"tpid":2}`), cometv1alpha1.ChangeClassDisruptive},
		"no rule":                {replace("/other", `{"a":1}`), replace("/other", `{"a":2}`), cometv1alpha1.ChangeClassDisruptive},
		"two rules of a length":  {replace(eth1+"/config", `{"description":"a"}`), replace(eth1+"/config", `{"description":"b"}`), cometv1alpha1.ChangeClassSessionReset},
		"a deeper rule":          {replace("/lists", `{}`), replace("/lists", `{"other":1}`), cometv1alpha1.ChangeClassSessionReset},
		"a rule with a lost key": {replace("/lists", `{"list":[{"id":1}]}`), replace("/lists", `{"list":[{"id":2}]}`), cometv1alpha1.ChangeClassSessionReset},
		"the worst of several":   {replace(eth1+"/config", `{"mtu":9000,"description":"a"}`), replace(eth1+"/config", `{"mtu":1500,"description":"b"}`), cometv1alpha1.ChangeClassInterfaceFlap},
	} {
		t.Run(name, func(t *testing.T) {
			if d := mustDiff(t, setting(tc.rendered), in, tc.config); d.Class != tc.want {
				t.Errorf("class = %s, want %s; diff:\n%s", d.Class, tc.want, d.Text)
			}
		})
	}
}

// A NoChange rule does not hide that something changes.
func TestDiffNoChangeRule(t *testing.T) {
	in := owning(t, "/other")
	in.Platform.Status.Declaration.ChangeClasses = []cometv1alpha1.PlatformChangeClassRule{{Path: "/other", Class: cometv1alpha1.PlatformChangeClassNoChange}}
	for name, tc := range map[string]struct {
		rendered, config string
		want             cometv1alpha1.ChangeClass
	}{
		"equal":            {`{"a":1}`, `{"a":1}`, cometv1alpha1.ChangeClassNoChange},
		"another value":    {`{"a":1}`, `{"a":2}`, cometv1alpha1.ChangeClassNonDisruptive},
		"an added leaf":    {`{"a":1,"b":1}`, `{"a":1}`, cometv1alpha1.ChangeClassNonDisruptive},
		"a removed leaf":   {`{"a":1}`, `{"a":1,"b":1}`, cometv1alpha1.ChangeClassNonDisruptive},
		"an added entry":   {`{"l":[{"id":1},{"id":2}]}`, `{"l":[{"id":1}]}`, cometv1alpha1.ChangeClassNonDisruptive},
		"a removed entry":  {`{"l":[{"id":1}]}`, `{"l":[{"id":1},{"id":2}]}`, cometv1alpha1.ChangeClassNonDisruptive},
		"another position": {`{"l":[{"id":1},{"id":2}]}`, `{"l":[{"id":2},{"id":1}]}`, cometv1alpha1.ChangeClassNonDisruptive},
	} {
		d := mustDiff(t, setting(replace("/other", tc.rendered)), in, replace("/other", tc.config))
		if d.Class != tc.want || slices.ContainsFunc(d.Paths, func(p cometv1alpha1.StagedPath) bool { return p.Class != tc.want }) {
			t.Errorf("%s: class %s and paths %v, want %s", name, d.Class, d.Paths, tc.want)
		}
	}
}

// An interface that comet deletes is a change also when the provider finds
// nothing in its config that differs from a default. For a subtree that the
// provider deletes, its canonical form decides.
func TestDiffDelete(t *testing.T) {
	const lo1 = "/interfaces/interface[name=lo1]"
	in := owning(t, "/interfaces/interface[name=*]", "/lacp/interfaces")
	in.Interfaces = []gnmi.Interface{{Name: "lo1", Type: "softwareLoopback", Configured: true}}
	p := compiles(&gpb.SetRequest{Delete: []*gpb.Path{replace("/lacp/interfaces", "").GetPath()}})
	unchanged := p.normalize
	p.normalize = func(*providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		return &providerv1alpha1.NormalizeResponse{Payload: payload(&providerv1alpha1.GNMIPayload{})}, nil
	}
	config := []*gpb.Update{replace(lo1+"/config", `{"enabled":true}`), replace("/lacp/interfaces", `{"system-priority":32768}`)}

	d := mustDiff(t, p, in, config...)
	if want := []cometv1alpha1.StagedPath{{Path: lo1, Class: cometv1alpha1.ChangeClassDisruptive}}; d.Class != cometv1alpha1.ChangeClassDisruptive || !slices.Equal(d.Paths, want) {
		t.Errorf("class %s and paths %v, want Disruptive and %v", d.Class, d.Paths, want)
	}
	if want := "- " + lo1 + "\n"; d.Text != want {
		t.Errorf("diff = %q, want %q", d.Text, want)
	}

	// The same request compared after it was applied: the element no longer
	// has lo1, so its delete removes nothing more. An lo1 that is back does.
	applied, after := mustRender(t, p, in), in
	after.Interfaces = nil
	if d, err := Diff(t.Context(), p, after, applied, config[1:]); err != nil || d.Class != cometv1alpha1.ChangeClassNoChange || d.Text != "" {
		t.Errorf("class %s and diff %q after the delete of lo1 was applied (%v), want no difference", d.Class, d.Text, err)
	}
	if d, err := Diff(t.Context(), p, in, applied, config); err != nil || d.Class != cometv1alpha1.ChangeClassDisruptive {
		t.Errorf("class %s with lo1 back after the delete was applied (%v), want Disruptive", d.Class, err)
	}

	in.Interfaces = nil
	if d := mustDiff(t, p, in, config[1]); d.Class != cometv1alpha1.ChangeClassNoChange || d.Text != "" {
		t.Errorf("class %s and diff %q for a subtree with defaults only, want no difference", d.Class, d.Text)
	}
	p.normalize = unchanged
	if d := mustDiff(t, p, in, config[1]); d.Class == cometv1alpha1.ChangeClassNoChange {
		t.Error("a subtree with config is deleted without a difference")
	}
}

// Config outside the owned paths cannot be compared, so the provider must not
// return any.
func TestDiffRefusesConfigOutsideOwnedPaths(t *testing.T) {
	const instance = "/network-instances/network-instance[name=default]"
	in := owning(t, instance+"/vlans")
	for name, tc := range map[string]struct {
		extra *gpb.Update
		ok    bool
	}{
		"nothing":              {nil, true},
		"another subtree":      {replace("/system/config/hostname", `"leaf1"`), false},
		"another entry":        {replace("/network-instances/network-instance[name=other]/vlans/mode", `1`), false},
		"another origin":       {&gpb.Update{Path: &gpb.Path{Origin: "native", Elem: replace(instance+"/vlans/mode", "").GetPath().GetElem()}, Val: replace("/", `1`).GetVal()}, false},
		"the key above":        {replace(instance+"/name", `"default"`), true},
		"the key in config":    {replace(instance+"/config/name", `"default"`), true},
		"another key above":    {replace(instance+"/config/name", `"other"`), false},
		"the key of a sibling": {replace("/network-instances/network-instance[name=other]/name", `"other"`), false},
		"a leaf above":         {replace(instance+"/config/type", `"DEFAULT_INSTANCE"`), false},
	} {
		t.Run(name, func(t *testing.T) {
			p := setting(replace(instance+"/vlans", `{"mode":1}`))
			p.normalize = func(req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
				out := req.GetPayload()
				if tc.extra != nil {
					out.GetGnmi().GetNotifications()[0].Update = append(out.GetGnmi().GetNotifications()[0].GetUpdate(), tc.extra)
				}

				return &providerv1alpha1.NormalizeResponse{Payload: out}, nil
			}
			d, err := diffOf(t, p, in, replace(instance+"/vlans", `{"mode":1}`))
			if tc.ok {
				if err != nil || d.Class != cometv1alpha1.ChangeClassNoChange {
					t.Errorf("difference %+v and error %v, want no change", d, err)
				}
			} else if !errors.Is(err, ErrProvider) || !strings.Contains(err.Error(), "outside the platform's owned paths") {
				t.Errorf("error = %v, want ErrProvider for config outside the owned paths", err)
			}
		})
	}
}

// Which list keys can be shown.
func TestDiffKeys(t *testing.T) {
	const secret = "s3cr3t-hash"
	in := owning(t, "/system", "/interfaces/interface[name=*]")
	in.Platform.Status.Declaration.ChangeClasses = []cometv1alpha1.PlatformChangeClassRule{
		{Path: "/system/vlans/vlan[id=*]", Class: cometv1alpha1.PlatformChangeClassNonDisruptive},
	}
	p := setting(replace("/system", `{}`))
	// The provider splits the list by keys that it made from the entries.
	request := []*gpb.Update{replace("/system/users/user[hash=abc][name=admin]/role", `"a"`)}
	first := true
	p.normalize = func(req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		if first {
			first = false

			return &providerv1alpha1.NormalizeResponse{Payload: payload(&providerv1alpha1.GNMIPayload{Notifications: []*gpb.Notification{{Update: request}}})}, nil
		}

		return &providerv1alpha1.NormalizeResponse{Payload: req.GetPayload()}, nil
	}
	d := mustDiff(t, p, in,
		replace("/system/users/user[hash="+secret+"][name=bob]/role", `"b"`),
		replace("/system/users/user[hash="+secret+"][name=admin]/role", `"b"`),
		replace("/system/vlans/vlan[id=20]/name", `"old"`),
	)
	shown := d.Text
	for _, p := range d.Paths {
		shown += p.Path + "\n"
	}
	for _, hidden := range []string{secret, "bob"} {
		if strings.Contains(shown, hidden) {
			t.Errorf("the difference shows %q, which only the element has:\n%s", hidden, shown)
		}
	}
	for _, path := range []string{
		"/system/users/user[hash=abc][name=admin]/role",
		"/system/users/user[hash=(value withheld)][name=(value withheld)]/role",
		// The request has this name too.
		"/system/users/user[hash=(value withheld)][name=admin]/role",
		// The platform names this key, so a removed entry stays readable.
		"/system/vlans/vlan[id=20]/name",
	} {
		if !strings.Contains(d.Text, " "+path+": ") || !slices.ContainsFunc(d.Paths, func(p cometv1alpha1.StagedPath) bool { return p.Path == path }) {
			t.Errorf("the difference does not name %s:\n%s", path, shown)
		}
	}
}

func TestDiffWithholds(t *testing.T) {
	const secret = "s3cr3t-value"
	in := owning(t, "/system", "/interfaces/interface[name=*]")
	p := setting(replace("/system", `{"config":{"hostname":"leaf1","mode":1},"empty":{}}`))
	d := mustDiff(t, p, in,
		replace("/system/config/hostname", `"old"`),
		replace("/system/config/password", `"`+secret+`"`),
		replace("/system/config/mode", `[{"key":"`+secret+`"}]`),
		replace("/system/empty", `{"token":"`+secret+`"}`),
		// The reference provider makes such keys for a list it does not know.
		replace("/system/users/user[name=admin][hash="+secret+"]/role", `"`+secret+`"`),
	)
	shown := d.Text
	for _, path := range d.Paths {
		shown += path.Path
	}
	if strings.Contains(shown, secret) {
		t.Errorf("the difference shows a value that the request does not set:\n%s", shown)
	}
	for _, line := range []string{
		`~ /system/config/hostname: "old" -> "leaf1"`,
		`- /system/config/password: (value withheld)`,
		`- /system/config/mode[#=1]/key: (value withheld)`,
		`- /system/empty/token: (value withheld)`,
		`- /system/users/user[hash=(value withheld)][name=(value withheld)]/role: (value withheld)`,
	} {
		if !strings.Contains(d.Text, line+"\n") {
			t.Errorf("the diff has no line %q:\n%s", line, d.Text)
		}
	}

	t.Run("control characters", func(t *testing.T) {
		d := mustDiff(t, setting(replace("/system", `{"a":"x\u202ey"}`)), in)
		if want := "+ /system/a: \"x\uFFFDy\"\n"; d.Text != want {
			t.Errorf("diff = %q, want %q", d.Text, want)
		}
	})
	t.Run("uncovered", func(t *testing.T) {
		_, err := diffOf(t, setting(replace("/system/config", `{}`)), in, replace("/system/users/user[hash="+secret+"]/role", `"`+secret+`"`))
		wantRefused(t, err, "/system/users: ", "the element has owned config here that the rendered request neither replaces nor deletes")
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the refusal shows a value: %v", err)
		}
	})
}

func TestDiffBounds(t *testing.T) {
	in := owning(t, "/a", "/z")
	in.Platform.Status.Declaration.ChangeClasses = []cometv1alpha1.PlatformChangeClassRule{{Path: "/a", Class: cometv1alpha1.PlatformChangeClassNonDisruptive}}
	// many has n leaves whose names have the given length.
	many := func(n, length int, value string) string {
		leaves := map[string]string{}
		for i := range n {
			leaves[fmt.Sprintf("%0*d", length, i)] = value
		}
		out, err := json.Marshal(leaves)
		if err != nil {
			t.Fatal(err)
		}

		return string(out)
	}
	for name, tc := range map[string]struct {
		leaves    string
		wantPaths int
		truncated bool
	}{
		"at the limit":       {many(maxPaths-1, 4, "x"), maxPaths, false},
		"too many paths":     {many(maxPaths, 4, "x"), maxPaths, true},
		"too much diff":      {many(100, 4, strings.Repeat("x", 1000)), 101, true},
		"too long a path":    {many(3, maxPathBytes, "x"), 2, true},
		"too long a value":   {many(1, 4, strings.Repeat("ü", maxValueBytes)), 2, true},
		"a value that grows": {`{"a":"` + strings.Repeat(`\u202e`, maxValueBytes/3) + `"}`, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			// The one Disruptive change sorts last by path.
			d := mustDiff(t, setting(replace("/a", tc.leaves), replace("/z", `{"last":1}`)), in)
			if len(d.Paths) != tc.wantPaths || d.Truncated != tc.truncated {
				t.Errorf("%d paths, truncated %t, want %d and %t", len(d.Paths), d.Truncated, tc.wantPaths, tc.truncated)
			}
			if d.Class != cometv1alpha1.ChangeClassDisruptive || d.Paths[0].Path != "/z/last" {
				t.Errorf("class %s, first path %v, want the most disruptive change to survive", d.Class, d.Paths[0])
			}
			wantBounded(t, d)
		})
	}

	t.Run("too many bytes of paths", func(t *testing.T) {
		d := mustDiff(t, setting(replace("/a", many(maxPaths, 900, "x"))), in)
		if len(d.Paths) >= maxPaths || !d.Truncated {
			t.Errorf("%d paths, truncated %t, want fewer than %d and marked", len(d.Paths), d.Truncated, maxPaths)
		}
		wantBounded(t, d)
	})
}

func wantBounded(t *testing.T, d *Difference) {
	t.Helper()
	size := 0
	for _, p := range d.Paths {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		size += len(raw) + 1
		if len(p.Path) > maxPathBytes {
			t.Errorf("a path has %d bytes, want at most %d", len(p.Path), maxPathBytes)
		}
	}
	if len(d.Paths) > maxPaths || size > maxPathsBytes {
		t.Errorf("%d paths of %d bytes, want at most %d of %d", len(d.Paths), size, maxPaths, maxPathsBytes)
	}
	if len(d.Text) > maxDiffBytes || !strings.HasSuffix(d.Text, "\n") || !utf8.ValidString(d.Text) {
		t.Errorf("the diff has %d bytes and ends in %q, want at most %d and whole lines", len(d.Text), d.Text[len(d.Text)-10:], maxDiffBytes)
	}
}

// The request would leave such config on the element, and the diff would not
// show it.
func TestDiffRefusesUncoveredConfig(t *testing.T) {
	const instance = "/network-instances/network-instance[name=default]"
	in := owning(t, instance+"/vlans", "/lacp/interfaces")
	p := setting(replace("/lacp/interfaces", `{}`))
	_, err := diffOf(t, p, in, replace(instance+"/vlans", `{"vlan":[{"vlan-id":10}]}`))
	wantRefused(t, err, instance+"/vlans: ", "neither replaces nor deletes")

	p = compiles(&gpb.SetRequest{Delete: []*gpb.Path{replace(instance+"/vlans", "").GetPath()}})
	d := mustDiff(t, p, in, replace(instance+"/vlans", `{"mode":1}`))
	if want := "- " + instance + "/vlans/mode: (value withheld)\n"; d.Text != want {
		t.Errorf("diff = %q, want %q", d.Text, want)
	}
}

func TestDiffProviderErrors(t *testing.T) {
	const secret = "s3cr3t-value"
	for name, normalize := range map[string]func(*providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error){
		"code InvalidArgument": func(*providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
			return nil, status.Error(codes.InvalidArgument, "cannot read "+secret)
		},
		"not JSON": func(*providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
			return &providerv1alpha1.NormalizeResponse{Payload: payload(&providerv1alpha1.GNMIPayload{
				Notifications: []*gpb.Notification{{Update: []*gpb.Update{replace("/system/a", `{"`+secret)}}},
			})}, nil
		},
		"no gNMI payload": func(*providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
			return &providerv1alpha1.NormalizeResponse{}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := setting(replace("/system", `{"a":1}`))
			p.normalize = normalize
			_, err := diffOf(t, p, owning(t, "/system"))
			if !errors.Is(err, ErrProvider) || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), secret) {
				t.Errorf("error = %v, want ErrProvider with %q and no value", err, name)
			}
		})
	}
}
