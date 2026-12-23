package format

// UserInstructions is the complete session-scoped replacement for prepared
// user-level model-input standing guidance, including prepared SOUL.md/persona and
// applicable AGENTS.md or CLAUDE.md guidance. It is selected by intended
// placement and authority, not a producer, file, or provider message role.
// Dynamically triggered guidance enters chronological EffectiveInput with
// attribution rather than retroactively replacing this standing value. Latest
// replacement wins across runs; nil and empty Blocks explicitly clear it.
// Assignment shares Blocks and children; Clone detaches them. Session scope
// comes from the root history envelope.
//
//dtogen:validate validateLocal
//dtogen:include
type UserInstructions struct {
	// Blocks preserves prepared contribution order and boundaries, including
	// duplicate contents and empty blocks, with unique keys within this whole
	// replacement. Slice order, not keys, determines order; this is not a patch API.
	Blocks []InstructionBlock `cbor:"b"`
}

// Validate checks all prepared blocks, provenance, and key uniqueness without
// operational limits.
func (v UserInstructions) Validate() error {
	for _, block := range v.Blocks {
		if err := block.Validate(); err != nil {
			return err
		}
	}
	return v.validateLocal()
}

// --- Package-internal caller surface ---

// validateLocal checks key uniqueness after bounded child traversal.
func (v UserInstructions) validateLocal() error { return validateInstructionKeys(v.Blocks) }
