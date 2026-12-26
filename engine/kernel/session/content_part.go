package session

import sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"

// ContentPart holds exactly one text or media branch. Zero is invalid.
// Assignment borrows pointers and bytes; Clone detaches them.
type ContentPart = sessionformat.ContentPart

// ContentPartView retains immutable backing storage. Capture and navigation cost
// O(1); zero has neither union branch present.
//
//dtogen:include
type ContentPartView struct{ value *sessionformat.ContentPart }
