package accesspass

import (
	"encoding/hex"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"
)

// Memo is the 32-byte Tempo transfer memo for a resource URL.
// It is keccak256 of the exact URL bytes.
func Memo(resourceURL string) string {
	sum := crypto.Keccak256([]byte(resourceURL))
	return "0x" + hex.EncodeToString(sum)
}

func sameHex(a, b string) bool {
	return strings.EqualFold(strings.TrimPrefix(a, "0x"), strings.TrimPrefix(b, "0x"))
}
