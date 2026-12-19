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

// ShareableObservation reports whether o is current-owner curated formal
// knowledge eligible for same-project cross-Bot read-only visibility. Live and
// time-bound checks stay in the query layer.
func ShareableObservation(o Observation) bool {
	return o.Project != "" && o.TrustTier == TrustCurated &&
		o.SourceKind == SourceUser && SharedKnowledgeType(o.Type)
}
