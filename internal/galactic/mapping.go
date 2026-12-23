// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"k8s.io/utils/ptr"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// The functions here map Galactic's session settings to comet's, as
// docs/api/galactic-field-mapping.md lists them. A Galactic field with no
// comet counterpart (every frr block, for one) is dropped. They never change
// their argument, which can be an object in the informer cache.

// mapTransport maps a transport's four settings, and sets localAddress to the
// given address. It returns nil when nothing is set. The BFD profile is not
// copied here: it becomes the bfd block (mapBFD).
func mapTransport(in *galacticv1alpha1.BGPPeerTransport, localAddress *string) *cometv1alpha1.BGPTransport {
	out := &cometv1alpha1.BGPTransport{LocalAddress: copyPtr(localAddress)}
	if in != nil {
		out.EBGPMultihopTTL = copyPtr(in.EBGPMultihopTTL)
		out.AdvertisementIntervalSeconds = copyPtr(in.AdvertisementIntervalSeconds)
		out.ConnectRetrySeconds = copyPtr(in.ConnectRetrySeconds)
		out.ExtendedNextHop = copyPtr(in.ExtendedNextHop)
	}
	if *out == (cometv1alpha1.BGPTransport{}) {
		return nil
	}

	return out
}

// mapBFD turns a named BFD profile into BFD turned on. The profile's timers
// are not read, so the element's platform keeps its own.
func mapBFD(in *galacticv1alpha1.BGPPeerTransport) *cometv1alpha1.BGPBFD {
	if in == nil || in.BFDProfile == nil || *in.BFDProfile == "" {
		return nil
	}

	return &cometv1alpha1.BGPBFD{Enabled: true}
}

// mapFamilySettings maps every family's settings, in the order given.
func mapFamilySettings(in []galacticv1alpha1.BGPPeerFamilySettings) []cometv1alpha1.BGPFamilySettings {
	var out []cometv1alpha1.BGPFamilySettings
	for i := range in {
		out = append(out, mapFamily(&in[i]))
	}

	return out
}

func mapFamily(in *galacticv1alpha1.BGPPeerFamilySettings) cometv1alpha1.BGPFamilySettings {
	out := cometv1alpha1.BGPFamilySettings{
		AFI:                        cometv1alpha1.AFI(in.AFI),
		SAFI:                       cometv1alpha1.SAFI(in.SAFI),
		SoftReconfigurationInbound: copyPtr(in.SoftReconfigurationInbound),
		AllowASIn:                  copyPtr(in.AllowASIn),
		RouteReflectorClient:       copyPtr(in.RouteReflectorClient),
	}
	if in.PrefixLimit != nil {
		out.PrefixLimit = &cometv1alpha1.BGPPrefixLimit{
			Maximum:                 in.PrefixLimit.Maximum,
			WarningThresholdPercent: copyPtr(in.PrefixLimit.WarningThresholdPercent),
			Action:                  cometv1alpha1.BGPPrefixLimitAction(in.PrefixLimit.Action),
			RestartMinutes:          copyPtr(in.PrefixLimit.RestartMinutes),
		}
	}
	if in.SendCommunity != nil {
		out.SendCommunity = ptr.To(cometv1alpha1.SendCommunityType(*in.SendCommunity))
	}
	if in.NextHopMode != nil {
		out.NextHopMode = ptr.To(cometv1alpha1.BGPNextHopMode(*in.NextHopMode))
	}
	if in.ImportPolicyRef != nil {
		out.ImportPolicyRef = &cometv1alpha1.LocalObjectRef{Name: in.ImportPolicyRef.Name}
	}
	if in.ExportPolicyRef != nil {
		out.ExportPolicyRef = &cometv1alpha1.LocalObjectRef{Name: in.ExportPolicyRef.Name}
	}

	return out
}

func copyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}

	return ptr.To(*p)
}
