// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// secretWords are the words that, in a field's Go name, JSON name or type
// name, suggest the field holds secret material or points at it. Matching is
// by whole word, so keepaliveTime or an Author field would not match.
var secretWords = []string{
	"auth", "authentication", "cert", "certificate", "credential", "credentials",
	"hmac", "key", "keys", "md5", "pass", "passphrase", "passwd", "password",
	"private", "psk", "pwd", "salt", "secret", "secrets", "token",
}

// opaqueTypes are types that hold arbitrary data, which could carry secret
// material under any field name. Intent is typed, so none may appear.
var opaqueTypes = []string{"RawExtension", "JSON", "Unknown"}

// nameWords splits a Go or JSON identifier into lowercase words at case
// changes, digits-to-letter boundaries and non-letters: AuthSecretRef gives
// auth, secret, ref; MD5Key gives md5, key; ipv6LinkLocalOnly gives ipv6,
// link, local, only.
func nameWords(name string) []string {
	runes := []rune(name)
	var words []string
	start := 0
	flush := func(end int) {
		if end > start {
			words = append(words, strings.ToLower(string(runes[start:end])))
		}
		start = end
	}
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			start = i + 1

			continue
		}
		if i == start {
			continue
		}
		prev := runes[i-1]
		switch {
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			// fooBar: a word starts at B.
			flush(i)
		case unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) && unicode.IsUpper(prev):
			// HTTPServer: a word starts at S.
			flush(i)
		case unicode.IsLetter(r) && unicode.IsDigit(prev) && unicode.IsUpper(r):
			// MD5Key: a word starts at K.
			flush(i)
		}
	}
	flush(len(runes))

	return words
}

// secretFindings walks t and returns one finding per field whose Go name,
// JSON name or type name contains a secret word, and per field of an
// interface or opaque type. Kubernetes' own metav1 types are not walked.
func secretFindings(t reflect.Type) []string {
	var findings []string
	seen := map[reflect.Type]bool{}
	metaPkg := reflect.TypeFor[metav1.ObjectMeta]().PkgPath()

	var walk func(t reflect.Type, path string)
	walk = func(t reflect.Type, path string) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t] || t.PkgPath() == metaPkg {
			return
		}
		seen[t] = true
		for f := range t.Fields() {
			jsonName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			fieldPath := path + "." + f.Name
			ft := f.Type
			for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array || ft.Kind() == reflect.Map {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Interface || slices.Contains(opaqueTypes, ft.Name()) {
				findings = append(findings, fmt.Sprintf("%s (opaque type %s)", fieldPath, ft))
			}
			for _, name := range []string{f.Name, jsonName, ft.Name()} {
				for _, w := range nameWords(name) {
					if slices.Contains(secretWords, w) {
						findings = append(findings, fmt.Sprintf("%s (%q has the word %q)", fieldPath, name, w))
					}
				}
			}
			walk(f.Type, fieldPath)
		}
	}
	walk(t, t.Name())

	return findings
}

// TestIntentTypesCarryNoSecrets checks that no intent type has a field
// whose name or type suggests secret material. The design models no BGP
// session authentication, so intent, revisions and digests hold no secrets
// (docs/design.md#security).
func TestIntentTypesCarryNoSecrets(t *testing.T) {
	objects := intentObjects()
	if len(objects) != 20 {
		t.Fatalf("intentObjects() has %d objects, want 20 (10 kinds and their lists)", len(objects))
	}
	for _, obj := range objects {
		typ := reflect.TypeOf(obj).Elem()
		for _, finding := range secretFindings(typ) {
			t.Errorf("secret-looking field: %s", finding)
		}
	}
}

// fakeSecretReference stands in for a reference to a Secret, such as
// corev1.SecretKeySelector.
type fakeSecretReference struct {
	Name string `json:"name"`
}

// plantedSecrets is the control for TestIntentTypesCarryNoSecrets: each
// field is one way secret material could enter an intent type.
type plantedSecrets struct {
	Spec struct {
		AuthSecretRef *fakeSecretReference `json:"authSecretRef,omitempty"`
		Peers         []struct {
			Password string `json:"password"`
		} `json:"peers"`
		MD5Key         string                `json:"md5Key"`
		Session        fakeSecretReference   `json:"session"`
		Opaque         string                `json:"tcpAOKey"`
		Authentication map[string]string     `json:"authentication"`
		Blob           *runtime.RawExtension `json:"blob,omitempty"`
		Extra          any                   `json:"extra,omitempty"`
		PrivatePem     string                `json:"privatePem"`
	} `json:"spec"`
}

func TestSecretFindingsFlagsPlantedFields(t *testing.T) {
	got := strings.Join(secretFindings(reflect.TypeFor[plantedSecrets]()), "\n")
	for _, want := range []string{
		"plantedSecrets.Spec.AuthSecretRef",
		"plantedSecrets.Spec.Peers.Password",
		"plantedSecrets.Spec.MD5Key",
		"plantedSecrets.Spec.Session (\"fakeSecretReference\"",
		"plantedSecrets.Spec.Opaque (\"tcpAOKey\"",
		"plantedSecrets.Spec.Authentication",
		"plantedSecrets.Spec.Blob (opaque type",
		"plantedSecrets.Spec.Extra (opaque type",
		"plantedSecrets.Spec.PrivatePem",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("findings miss %s; got:\n%s", want, got)
		}
	}
}

func TestNameWords(t *testing.T) {
	tests := []struct {
		name string
		want []string
	}{
		{"AuthSecretRef", []string{"auth", "secret", "ref"}},
		{"MD5Key", []string{"md5", "key"}},
		{"tcpAOKey", []string{"tcp", "ao", "key"}},
		{"ipv6LinkLocalOnly", []string{"ipv6", "link", "local", "only"}},
		{"KeepaliveTime", []string{"keepalive", "time"}},
		{"VLANID", []string{"vlanid"}},
		{"Author", []string{"author"}},
		{"Passive", []string{"passive"}},
		{"ebgpMultihopTTL", []string{"ebgp", "multihop", "ttl"}},
	}
	for _, tt := range tests {
		if got := nameWords(tt.name); !slices.Equal(got, tt.want) {
			t.Errorf("nameWords(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
}
