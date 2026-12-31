//go:generate go -C ../../.. run ./internal/dtogen/cmd/dtogen -dir codec/internal/fixture -emit cbor,clone,equal -out zz_cbor_generated.go

// Package fixture contains unrelated DTO families used to qualify generated codecs.
package fixture
