package server

// badUTF8 is the orphaned-lead-byte sequence from issue #402 (an em dash's E2
// lead byte retained while its continuation bytes are lost) — a value protobuf
// string fields reject at marshal time.
const badUTF8 = "\xe2M-^@M-^T"
