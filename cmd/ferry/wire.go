package main

import (
	"crypto/ed25519"

	"github.com/zeebo/blake3"
)

// blake3Of hashes a public key the way the protocol derives a device id.
func blake3Of(pk ed25519.PublicKey) [32]byte { return blake3.Sum256(pk) }
