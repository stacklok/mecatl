package server

// The guards for root-module surfaces, memory.CallerStore and the
// internal/syscaller.Root registry of system principals, and their tables are in
// internal/serverintegration (#3195); server.ValidateClassifiedNames validates
// each entry there. The Service surface guard (ClassifyServiceBoundaries) and the
// shared comparison helpers stay in classification.go.

// ClassifyAllBoundaries runs every server-owned classified surface's guard (the
// Service's) and returns its findings — the single entry point
// TestInvariant_owned_access_is_classified drives (AC5.1).
func ClassifyAllBoundaries() []error {
	return ClassifyServiceBoundaries()
}
