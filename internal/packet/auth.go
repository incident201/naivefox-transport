package packet

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
)

const ExporterLabel = "EXPORTER-NaiveFox-packet"
const ExporterContext = "naivefox/https"
const MACSize = 16

func Secret(state tls.ConnectionState) ([]byte, error) {
	return state.ExportKeyingMaterial(ExporterLabel, []byte(ExporterContext), 32)
}

// MACDigest authenticates direction, operation, routing identity, counters and
// the precomputed SHA-256 body digest, returning a 128-bit truncated HMAC-SHA256.
func MACDigest(secret []byte, operation, session string, sequence, cursor uint64, digest [32]byte) []byte {
	mac := hmac.New(sha256.New, secret)
	for _, field := range [][]byte{[]byte("naivefox-packet"), []byte(operation), []byte(session)} {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(field)))
		mac.Write(length[:])
		mac.Write(field)
	}
	var counters [16]byte
	binary.BigEndian.PutUint64(counters[:8], sequence)
	binary.BigEndian.PutUint64(counters[8:], cursor)
	mac.Write(counters[:])
	mac.Write(digest[:])
	sum := mac.Sum(nil)
	return sum[:MACSize]
}

// MAC authenticates direction, operation, routing identity, counters and exact
// body. HTTP status or a visible session identifier is never an acknowledgement.
func MAC(secret []byte, operation, session string, sequence, cursor uint64, body []byte) []byte {
	return MACDigest(secret, operation, session, sequence, cursor, sha256.Sum256(body))
}

func VerifyDigest(secret []byte, operation, session string, sequence, cursor uint64, digest [32]byte, tag []byte) bool {
	return len(secret) == 32 && len(tag) == MACSize &&
		hmac.Equal(tag, MACDigest(secret, operation, session, sequence, cursor, digest))
}

func Verify(secret []byte, operation, session string, sequence, cursor uint64, body, tag []byte) bool {
	return len(secret) == 32 && len(tag) == MACSize &&
		hmac.Equal(tag, MAC(secret, operation, session, sequence, cursor, body))
}
