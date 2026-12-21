package memory

// SharedKnowledgeTypes is the explicit allowlist of observation types that may
// be shared read-only with other Bots in the same project. Preference,
// context, episodic session-derived notes and dream journals stay private.
var SharedKnowledgeTypes = []ObsType{
	TypeDecision, TypeBugfix, TypePattern, TypeArchitecture,
	TypeCorrection, TypeConvention, TypeSemantic, TypeProcedural,
}

// SharedKnowledgeType reports whether t is shareable formal knowledge.
func SharedKnowledgeType(t ObsType) bool {
	for _, allowed := range SharedKnowledgeTypes {
		if t == allowed {
			return true
		}
	}
	return false
}

// ShareableObservation reports whether o is curated formal knowledge eligible
// for same-project cross-Bot read-only visibility under legacy-compatible
// policy: an explicit trusted current approve allows agent_inference (or any
// other source kind) without rewriting source_kind; reject/revoke/stale and
// imported untrusted approve statuses block; without verification events only
// user+curated is legacy shareable. Under strict mode an unverified legacy row
// additionally needs the server-recorded LegacyBaseline marker. Live/time-bound
// checks stay in the query layer.
func ShareableObservation(o Observation) bool {
	return shareableForVerification(o, false)
}

// shareableForVerification applies the strict policy flag consistently in Go
// predicates after SQL has already applied the same projection.
func shareableForVerification(o Observation, requireVerification bool) bool {
	if o.Project == "" || o.TrustTier != TrustCurated || !SharedKnowledgeType(o.Type) {
		return false
	}
	if o.VerificationStatus == VerificationStatusApproved {
		return true
	}
	if o.VerificationStatus != "" || o.SourceKind != SourceUser {
		return false
	}
	if !requireVerification {
		return true
	}
	return o.LegacyBaseline
}
