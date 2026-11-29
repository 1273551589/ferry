package main

import (
	"crypto/ed25519"

	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// blake3Of hashes a public key the way the protocol derives a device id.
func blake3Of(pk ed25519.PublicKey) [32]byte { return blake3.Sum256(pk) }

// deviceIDOfIdentity derives the wire device id from an identity.
func deviceIDOfIdentity(idt interface {
	PublicKey() ed25519.PublicKey
}) proto.DeviceID {
	var d proto.DeviceID
	sum := blake3.Sum256(idt.PublicKey())
	copy(d[:], sum[:8])
	return d
}
