// approval_device_trust.go — which paired devices are the owner's own.
//
// A device link says who it acts for (actor, role), but anyone who could mint
// one could write those fields. Before this file a grant carrying
// pairing:approve could approve a device pairing with a body-supplied
// {actor: "chaz", role: "owner"}, and that device could then answer approvals
// and OAuth consent as the owner. The rule now:
//
//   - A grant never mints an owner device link, and never mints a link
//     carrying approval:answer (serve_pairing.go). Grants are held by agents
//     and services; an owner device is a person on a paired screen.
//   - An owner device link is approved only by an existing owner device link
//     of the same actor (checkNoEscalation already keeps actor and role), and
//     the approver is recorded as the new link's parent.
//   - A device is TRUSTED as the owner's (ownerDeviceTrusted) only if it is an
//     owner device of the owner actor and its parent chain of live owner
//     device links reaches a root: a link id listed in approval.root_devices.
//     A link imported or minted under a grant (the Stage mirror, the share-link
//     routes) has a grant as its parent, so it is never trusted unless the
//     owner lists it as a root.
//   - The approval page additionally needs stage:approval:answer on the device (or
//     the device to be a root): not every trusted Stage screen answers
//     approvals, only those paired for it.
//
// Roots are configuration, not something a request can create: the owner
// lists the screens that are his in kernel.yaml. Revoking a root (or any link
// in a chain) removes trust from every device approved through it.
package engine

import "slices"

// ScopeApprovalAnswer is the device-link scope the approval page requires. It
// can be put on a new device only by an approval-capable owner device.
const ScopeApprovalAnswer = "stage:approval:answer"

// maxDeviceTrustDepth bounds the parent walk.
const maxDeviceTrustDepth = 8

func ownerDeviceShape(l *ShareLink) bool {
	return l != nil && l.Kind == ShareLinkKindDevice && l.Actor == oauthActor && l.Role == "owner"
}

func (s *Server) approvalRootDevice(linkID string) bool {
	return s.cfg != nil && linkID != "" && slices.Contains(s.cfg.ApprovalRootDevices, linkID)
}

// liveLinkByID finds a live link by id (the share-link store indexes by hash
// and surface; the table is small).
func (s *Server) liveLinkByID(id string) *ShareLink {
	if s.shareLinks == nil || id == "" {
		return nil
	}
	for _, l := range s.shareLinks.Snapshot() {
		if l.LinkID == id {
			return l
		}
	}
	return nil
}

// ownerDeviceTrusted reports whether l is the owner's own device: an owner
// device of the owner actor whose chain of live owner-device parents reaches a
// configured root.
func (s *Server) ownerDeviceTrusted(l *ShareLink) bool {
	cur := l
	for i := 0; i < maxDeviceTrustDepth; i++ {
		if !ownerDeviceShape(cur) {
			return false
		}
		if s.approvalRootDevice(cur.LinkID) {
			return true
		}
		cur = s.liveLinkByID(cur.Parent)
	}
	return false
}

// approvalCapableDevice reports whether l may answer approvals (and approve a
// new device carrying approval:answer): trusted, and either a root or paired
// with approval:answer.
func (s *Server) approvalCapableDevice(l *ShareLink) bool {
	if !s.ownerDeviceTrusted(l) {
		return false
	}
	return s.approvalRootDevice(l.LinkID) || slices.Contains(l.Scope, ScopeApprovalAnswer)
}
