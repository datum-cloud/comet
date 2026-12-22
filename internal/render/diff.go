// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package render

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/status"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// The bounds of a Difference, in line with the schema of StagedRevision. etcd
// refuses an object over 1.5 MiB, and the API server stores each path a second
// time, in the object's managed fields.
const (
	maxPaths      = 512
	maxPathsBytes = 128 << 10
	maxPathBytes  = 1024
	maxDiffBytes  = cometv1alpha1.StagedDiffMaxLength
	maxValueBytes = 1024
)

const (
	withheld = "(value withheld)"
	// position stands in for the key of an entry in a list that the provider
	// did not split by key, because its order matters.
	position = "#"
	cutMark  = "..."
)

// Detail is how much of a difference is returned.
type Detail int

const (
	// Bounded cuts a Difference to what a deployment's status holds, and
	// marks it Truncated when anything is left out.
	Bounded Detail = iota
	// Full returns every changed leaf, with whole paths and values. Such a
	// Difference has no bound, so it is for a caller that prints it and
	// never for one that stores it in an object.
	Full
)

// limits are the bounds of a Difference. A limit of 0 is none.
type limits struct {
	paths, pathsBytes, pathBytes, diffBytes, valueBytes int
}

func (d Detail) limits() limits {
	if d == Full {
		return limits{}
	}

	return limits{paths: maxPaths, pathsBytes: maxPathsBytes, pathBytes: maxPathBytes, diffBytes: maxDiffBytes, valueBytes: maxValueBytes}
}

// Difference is what applying a request would change, within the bounds of
// the deployment's status unless it was asked for in Full.
type Difference struct {
	// Class is the most disruptive class of any change, those cut from Paths
	// and Text included.
	Class cometv1alpha1.ChangeClass
	// Paths are the changed paths, the most disruptive first.
	Paths []cometv1alpha1.StagedPath
	// Text has a line per changed leaf, sorted by path: `+` for one the
	// request adds, `-` for one it removes, and `~` for one it changes. It
	// shows a value only of a leaf that the request sets.
	Text string
	// Truncated is whether Paths or Text leaves anything out.
	Truncated bool
}

// leaf is a leaf, a leaf-list or an empty container of normalized config.
type leaf struct {
	path *gpb.Path
	// value is canonical JSON.
	value string
}

// Diff compares a rendered request with config, the element's config under
// the platform's owned paths. The provider normalizes both. The error wraps
// ErrProvider, or is a RefusedError when the element has owned config that no
// operation covers: the request would leave it in place.
func Diff(ctx context.Context, provider providerv1alpha1.ProviderClient, in Input, r *Rendered, config []*gpb.Update) (*Difference, error) {
	return diff(ctx, provider, in, r, config, Bounded)
}

// Compare renders in.Revision for the interfaces the element has now, with
// Render's completion step, so a logical interface that only the element has
// is deleted, and compares config, the element's owned config, with it.
// in.Interfaces is taken from config. The errors are those of Render and
// Diff.
func Compare(ctx context.Context, provider providerv1alpha1.ProviderClient, in Input, config *gnmi.OwnedConfig, detail Detail) (*Rendered, *Difference, error) {
	in.Interfaces = config.Interfaces
	rendered, err := Render(ctx, provider, in)
	if err != nil {
		return nil, nil, err
	}
	difference, err := diff(ctx, provider, in, rendered, config.Updates, detail)
	if err != nil {
		return nil, nil, err
	}

	return rendered, difference, nil
}

func diff(ctx context.Context, provider providerv1alpha1.ProviderClient, in Input, r *Rendered, config []*gpb.Update, detail Detail) (*Difference, error) {
	rules, err := changeRules(in.Platform)
	if err != nil {
		return nil, err
	}
	var rendered []*gpb.Update
	// set holds the leaves whose value may be shown.
	set := map[string]leaf{}
	for _, op := range r.operations {
		if op.value == nil {
			continue
		}
		rendered = append(rendered, &gpb.Update{Path: op.path, Val: op.typedValue()})
		// Normalizing drops a leaf that is at its default, which the request
		// sets all the same.
		raw := map[string]leaf{}
		flatten(raw, op.path, decode(op.value))
		for id, l := range raw {
			if !positional(l.path) {
				set[id] = l
			}
		}
	}
	want, err := normalize(ctx, provider, in, r.owned, rendered)
	if err != nil {
		return nil, err
	}
	have, err := normalize(ctx, provider, in, r.owned, config)
	if err != nil {
		return nil, err
	}
	maps.Copy(set, want)

	keys := knownKeys{}
	for _, rule := range rules {
		keys.name(rule.path)
	}
	for _, p := range r.owned {
		keys.name(p)
	}
	for _, l := range want {
		keys.hold(l.path)
	}
	var removed []*gpb.Path
	for _, op := range r.operations {
		keys.hold(op.path)
		// A request is also compared after it was applied, with the
		// interfaces the element has then. The delete of an interface that is
		// gone removes nothing more.
		if op.removes && hasInterface(in.Interfaces, op.path) {
			removed = append(removed, op.path)
		}
	}
	if err := covered(have, r, keys); err != nil {
		return nil, err
	}

	return compare(want, have, set, removed, keys, rules, detail.limits()), nil
}

// hasInterface reports whether the element has the interface that path, the
// path of a delete that complete added, names.
func hasInterface(interfaces []gnmi.Interface, path *gpb.Path) bool {
	if len(path.GetElem()) < 2 {
		return true
	}
	name := path.Elem[1].Key["name"]

	return slices.ContainsFunc(interfaces, func(i gnmi.Interface) bool { return i.Name == name })
}

// normalize returns config in the provider's canonical form, by path. The
// provider has seen the element's config, so an error gives its code only.
func normalize(ctx context.Context, provider providerv1alpha1.ProviderClient, in Input, owned []*gpb.Path, updates []*gpb.Update) (map[string]leaf, error) {
	out := map[string]leaf{}
	if len(updates) == 0 {
		return out, nil
	}
	resp, err := provider.Normalize(ctx, &providerv1alpha1.NormalizeRequest{
		Target: target(in.Platform, in.OSTrain),
		Payload: &providerv1alpha1.Payload{
			Transport: providerv1alpha1.TransportGNMI,
			Body:      &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{Notifications: []*gpb.Notification{{Update: updates}}}},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: Normalize: code %s", ErrProvider, status.Code(err))
	}
	if resp.GetPayload().GetTransport() != providerv1alpha1.TransportGNMI {
		return nil, fmt.Errorf("%w: Normalize returned no gNMI payload", ErrProvider)
	}
	for _, n := range resp.GetPayload().GetGnmi().GetNotifications() {
		for _, u := range n.GetUpdate() {
			v, err := value(u.GetVal())
			if err != nil {
				return nil, err
			}
			flatten(out, join(n.GetPrefix(), u.GetPath()), v)
		}
	}
	for id, l := range out {
		if underAny(l.path, owned) {
			continue
		}
		if !keyAbove(l, owned) {
			// Left out, a difference there would go unseen.
			return nil, fmt.Errorf("%w: Normalize returned config outside the platform's owned paths", ErrProvider)
		}
		delete(out, id)
	}

	return out, nil
}

// keyAbove reports whether l is only the copy of the key of a list entry above
// an owned path. A provider that splits config by its schema adds those, and
// they say no more than the paths below them do.
func keyAbove(l leaf, owned []*gpb.Path) bool {
	entry := keyedEntry(l)

	return entry != nil && slices.ContainsFunc(owned, func(p *gpb.Path) bool {
		n := len(entry.GetElem())

		return len(p.GetElem()) > n && declaration.Under(entry, &gpb.Path{Origin: p.GetOrigin(), Elem: p.GetElem()[:n]})
	})
}

func value(val *gpb.TypedValue) (any, error) {
	var raw []byte
	switch v := val.GetValue().(type) {
	case *gpb.TypedValue_JsonIetfVal:
		raw = v.JsonIetfVal
	case *gpb.TypedValue_JsonVal:
		raw = v.JsonVal
	}
	// Valid limits how deep a value nests. Canonicalize does not.
	if json.Valid(raw) {
		if canonical, err := providerv1alpha1.Canonicalize(raw); err == nil {
			return decode(canonical), nil
		}
	}

	return nil, fmt.Errorf("%w: Normalize returned a value that is not JSON", ErrProvider)
}

// flatten splits v, the value at path, into leaves. It loses nothing: an empty
// container is a leaf, and the entries of a list are told apart by position.
func flatten(out map[string]leaf, path *gpb.Path, v any) {
	child := func(elem *gpb.PathElem) *gpb.Path {
		return &gpb.Path{Origin: path.GetOrigin(), Elem: append(slices.Clip(path.GetElem()), elem)}
	}
	switch v := v.(type) {
	case map[string]any:
		// Two modules can each have a member of the same name.
		count := map[string]int{}
		for name := range v {
			count[declaration.ElemName(name)]++
		}
		for name, member := range v {
			if short := declaration.ElemName(name); count[short] == 1 {
				name = short
			}
			flatten(out, child(&gpb.PathElem{Name: name}), member)
		}
		if len(v) > 0 {
			return
		}
	case []any:
		if slices.ContainsFunc(v, func(item any) bool { return !isScalar(item) }) {
			last := len(path.GetElem()) - 1
			for i, item := range v {
				index := map[string]string{position: strconv.Itoa(i + 1)}
				entry := child(&gpb.PathElem{Name: "", Key: index})
				if last >= 0 && len(path.GetElem()[last].GetKey()) == 0 {
					entry = &gpb.Path{Origin: path.GetOrigin(), Elem: slices.Clone(path.GetElem())}
					entry.Elem[last] = &gpb.PathElem{Name: path.GetElem()[last].GetName(), Key: index}
				}
				flatten(out, entry, item)
			}

			return
		}
	}
	// What was decoded from JSON always encodes.
	raw, _ := providerv1alpha1.CanonicalJSON(v)
	out[declaration.FormatPath(path)] = leaf{path: path, value: string(raw)}
}

func isScalar(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	default:
		return true
	}
}

func isPosition(elem *gpb.PathElem) bool {
	_, ok := elem.GetKey()[position]

	return ok
}

func positional(p *gpb.Path) bool { return slices.ContainsFunc(p.GetElem(), isPosition) }

// covered refuses a request that leaves some of the element's owned config in
// place. It would otherwise stay on the element, and never show in a diff.
func covered(have map[string]leaf, r *Rendered, keys knownKeys) error {
	left := map[string]bool{}
	for _, l := range have {
		if slices.ContainsFunc(r.operations, func(op operation) bool { return declaration.Under(l.path, op.path) }) {
			continue
		}
		// The highest node that no operation touches, within the owned path.
		subtree := &gpb.Path{Origin: l.path.GetOrigin()}
		for _, elem := range l.path.GetElem() {
			subtree.Elem = append(subtree.Elem, elem)
			if underAny(subtree, r.owned) &&
				!slices.ContainsFunc(r.operations, func(op operation) bool { return declaration.Overlaps(subtree, op.path) }) {
				break
			}
		}
		left[showPath(keys.hide(subtree))+": the element has owned config here that the rendered request neither replaces nor deletes"] = true
	}
	if len(left) == 0 {
		return nil
	}

	return &RefusedError{Reasons: slices.Sorted(maps.Keys(left))}
}

// compare describes how want differs from have. removed are the interfaces
// that the request deletes. Each is a change, also when the provider's
// canonical form of its config is empty.
func compare(want, have, set map[string]leaf, removed []*gpb.Path, keys knownKeys, rules []changeRule, lim limits) *Difference {
	all := maps.Clone(have)
	maps.Copy(all, want)
	gone := map[string]bool{}
	for _, p := range removed {
		id := declaration.FormatPath(p)
		all[id], gone[id] = leaf{path: p}, true
	}
	d := &Difference{Class: cometv1alpha1.ChangeClassNoChange}
	summary := map[string]cometv1alpha1.ChangeClass{}
	var text strings.Builder
	full := false
	for _, id := range slices.Sorted(maps.Keys(all)) {
		before, had := have[id]
		after, wanted := want[id]
		if !gone[id] {
			if had && wanted && before.value == after.value {
				continue
			}
			if !wanted && repeatsKey(before, want) || !had && repeatsKey(after, have) {
				continue
			}
		}
		path := all[id].path
		class := classify(path, rules)
		d.Class = worst(d.Class, class)

		shown, cut := summaryPath(keys.hide(path), lim)
		if old, ok := summary[shown]; ok {
			class = worst(old, class)
		}
		summary[shown] = class
		d.Truncated = d.Truncated || cut

		line, cut := "- "+shown+"\n", false
		if !gone[id] {
			line, cut = diffLine(keys.hide(path), before, had, after, wanted, set[id], lim)
		}
		d.Truncated = d.Truncated || cut
		if full = full || (lim.diffBytes > 0 && text.Len()+len(line) > lim.diffBytes); !full {
			text.WriteString(line)
		}
	}
	d.Text = text.String()

	for path, class := range summary {
		d.Paths = append(d.Paths, cometv1alpha1.StagedPath{Path: path, Class: class})
	}
	slices.SortFunc(d.Paths, func(a, b cometv1alpha1.StagedPath) int {
		return cmp.Or(cmp.Compare(b.Class.Rank(), a.Class.Rank()), cmp.Compare(a.Path, b.Path))
	})
	size := 0
	for i, p := range d.Paths {
		if lim.paths == 0 {
			break
		}
		raw, _ := json.Marshal(p)
		if size += len(raw) + 1; i == lim.paths || size > lim.pathsBytes {
			d.Paths = d.Paths[:i]
			full = true

			break
		}
	}
	d.Truncated = d.Truncated || full

	return d
}

// repeatsKey reports whether l is the copy of a list entry's key that
// OpenConfig puts in the entry or in its config container, for an entry that
// other has too. The path of the entry says as much. An unused port shows it:
// the declared config cannot hold the port's name, and the element does.
func repeatsKey(l leaf, other map[string]leaf) bool {
	at := keyedEntry(l)

	return at != nil && slices.ContainsFunc(slices.Collect(maps.Values(other)), func(o leaf) bool { return declaration.Under(o.path, at) })
}

// keyedEntry returns the path of the list entry whose key l is a copy of, or
// nil if l is anything else.
func keyedEntry(l leaf) *gpb.Path {
	elems := l.path.GetElem()
	if len(elems) < 2 {
		return nil
	}
	name := elems[len(elems)-1].GetName()
	entry := elems[:len(elems)-1]
	if len(entry) > 1 && entry[len(entry)-1].GetName() == "config" {
		entry = entry[:len(entry)-1]
	}
	key, ok := entry[len(entry)-1].GetKey()[name]
	if !ok || scalar(decode([]byte(l.value))) != key {
		return nil
	}

	return &gpb.Path{Origin: l.path.GetOrigin(), Elem: entry}
}

// diffLine describes one changed leaf, and reports whether it cut anything.
// set is the leaf as the request sets it, or empty.
func diffLine(path *gpb.Path, before leaf, had bool, after leaf, wanted bool, set leaf, lim limits) (string, bool) {
	at, cut := pathText(path, lim)
	show := func(v string) string {
		if set.path == nil {
			return withheld
		}
		cut = cut || (lim.valueBytes > 0 && len(printable(v, 0)) > lim.valueBytes)

		return printable(v, lim.valueBytes)
	}
	var line string
	switch {
	case !had:
		line = "+ " + at + ": " + show(after.value)
	case wanted:
		line = "~ " + at + ": " + show(before.value) + " -> " + show(after.value)
	case set.path != nil:
		// The request sets it to its default.
		line = "~ " + at + ": " + show(before.value) + " -> " + show(set.value)
	default:
		line = "- " + at + ": " + show(before.value)
	}

	return line + "\n", cut
}

// summaryPath is the path a change is summarized under: the changed leaf, or
// the list above it whose entries have no path of their own.
func summaryPath(p *gpb.Path, lim limits) (string, bool) {
	if i := slices.IndexFunc(p.GetElem(), isPosition); i >= 0 {
		elems := slices.Clone(p.GetElem()[:i+1])
		elems[i] = &gpb.PathElem{Name: elems[i].GetName()}
		p = &gpb.Path{Origin: p.GetOrigin(), Elem: elems}
	}

	return pathText(p, lim)
}

// pathText writes a path for a status. One that is too long gives its closest
// ancestor that fits, and true.
func pathText(p *gpb.Path, lim limits) (string, bool) {
	text := printable(declaration.FormatPath(p), 0)
	if lim.pathBytes == 0 {
		return text, false
	}
	cut := len(text) > lim.pathBytes
	for elems := p.GetElem(); len(text) > lim.pathBytes && len(elems) > 0; {
		elems = elems[:len(elems)-1]
		text = printable(declaration.FormatPath(&gpb.Path{Origin: p.GetOrigin(), Elem: elems}), 0)
	}

	return text, cut
}

// knownKeys holds the list keys that can be shown. Any other key was found on
// the element, and a provider may have made it from any leaf of the entry.
type knownKeys map[knownKey]bool

// knownKey is a key of a list, which is given by the names of the elements
// down to it.
type knownKey struct {
	list, key string
	// value is the one value that can be shown, or empty for every value.
	value string
}

// name adds the keys in a path of the platform. It says that they are keys
// of the list, so all their values can be shown.
func (k knownKeys) name(p *gpb.Path) {
	eachKey(p, func(list, key, _ string) { k[knownKey{list: list, key: key}] = true })
}

// hold adds the keys in a path of the request, with the value they have
// there. A provider can make up such a key, so another value of it stays
// withheld.
func (k knownKeys) hold(p *gpb.Path) {
	eachKey(p, func(list, key, value string) {
		if value != "" {
			k[knownKey{list, key, value}] = true
		}
	})
}

func eachKey(p *gpb.Path, visit func(list, key, value string)) {
	list := ""
	for _, elem := range p.GetElem() {
		list += "/" + declaration.ElemName(elem.GetName())
		for key, value := range elem.GetKey() {
			visit(list, key, value)
		}
	}
}

// hide returns p without the values of the keys that are not known.
func (k knownKeys) hide(p *gpb.Path) *gpb.Path {
	out := &gpb.Path{Origin: p.GetOrigin()}
	list := ""
	for _, elem := range p.GetElem() {
		list += "/" + declaration.ElemName(elem.GetName())
		shown := &gpb.PathElem{Name: elem.GetName(), Key: maps.Clone(elem.GetKey())}
		for key, value := range shown.GetKey() {
			if key != position && !k[knownKey{list: list, key: key}] && !k[knownKey{list, key, value}] {
				shown.Key[key] = withheld
			}
		}
		out.Elem = append(out.Elem, shown)
	}

	return out
}

type changeRule struct {
	path  *gpb.Path
	class cometv1alpha1.ChangeClass
}

func changeRules(platform *cometv1alpha1.Platform) ([]changeRule, error) {
	if platform.Status.Declaration == nil {
		return nil, refuse("platform %s has no published declaration", platform.Name)
	}
	var out []changeRule
	for _, rule := range platform.Status.Declaration.ChangeClasses {
		p, err := declaration.ParsePath(rule.Path)
		if err != nil {
			return nil, refuse("platform %s declares a change class for a path that cannot be read", platform.Name)
		}
		out = append(out, changeRule{path: p, class: cometv1alpha1.ChangeClass(rule.Class)})
	}

	return out, nil
}

// classify returns the class of the longest rule that matches a changed path,
// or Disruptive when none does. Of two rules that fit equally well it takes
// the more disruptive, and likewise for a rule that could be about the change
// but is deeper, or names a key that the path does not have. It is never
// NoChange, whatever a rule says, because the path did change.
func classify(p *gpb.Path, rules []changeRule) cometv1alpha1.ChangeClass {
	length := -1
	class := cometv1alpha1.ChangeClassDisruptive
	for _, rule := range rules {
		if !declaration.Under(p, rule.path) {
			continue
		}
		if n := len(rule.path.GetElem()); n > length {
			length, class = n, rule.class
		} else if n == length {
			class = worst(class, rule.class)
		}
	}
	for _, rule := range rules {
		if len(rule.path.GetElem()) > length && declaration.Overlaps(p, rule.path) && !declaration.Under(p, rule.path) {
			class = worst(class, rule.class)
		}
	}

	return worst(class, cometv1alpha1.ChangeClassNonDisruptive)
}

// worst returns the more disruptive of two classes, by ChangeClass.Rank.
func worst(a, b cometv1alpha1.ChangeClass) cometv1alpha1.ChangeClass {
	if b.Rank() > a.Rank() {
		return b
	}

	return a
}

// The bounds, in bytes, on each half of a refusal.
const maxReasonBytes = 256

// reason is a refusal: what it is about, and what is wrong with it.
func reason(at, wrong string) string {
	return printable(at, maxReasonBytes) + ": " + printable(wrong, maxReasonBytes)
}

func showPath(p *gpb.Path) string { return printable(declaration.FormatPath(p), maxReasonBytes) }

// printable replaces what does not print, and cuts text to limit bytes at a
// rune. A limit of 0 is none.
func printable(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return unicode.ReplacementChar
		}

		return r
	}, text)
	if limit == 0 || len(text) <= limit {
		return text
	}
	end := 0
	for i := range text {
		if i > limit-len(cutMark) {
			break
		}
		end = i
	}

	return text[:end] + cutMark
}
