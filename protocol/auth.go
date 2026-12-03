package protocol

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"hash"
	"io"

	"golang.org/x/crypto/md4"
)

// DigestLegacyMD4 is the auth digest [Negotiate] selects below protocol 30 when one side sent no digest list: MD4 with four zero bytes fed in ahead of the data (upstream CSUM_MD4_OLD).  It is never listed in a greeting.
const DigestLegacyMD4 = "md4-legacy"

// authChallengeSize is the amount of entropy in a challenge from [NewAuthChallenge], before encoding.
const authChallengeSize = 16

// NewAuthChallenge returns a fresh random challenge in the textual form it takes on the wire.
func NewAuthChallenge() (string, error) {
	var b [authChallengeSize]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(b[:]), nil
}

// SupportedAuthDigests returns the digests a daemon greeting offers for authentication, strongest first (upstream valid_auth_checksums).  Each end chooses from its peer's list by the order of its own, so lists have to agree on that order.
func SupportedAuthDigests() []string {
	return []string{"sha512", "sha256", "sha1", "md5", "md4"}
}

// AuthHash computes the response to an auth challenge: digest(password + challenge), where the challenge is the text exactly as it appeared on the wire (it is *not* decoded first).
//
// Supported digest names are those of [SupportedAuthDigests], and [DigestLegacyMD4].
//
// Source: .upstream/authenticate.c, `static void generate_hash(const char *in, const char *challenge, char *out)`.
func AuthHash(digest, password, challenge string) ([]byte, error) {
	var h hash.Hash
	switch digest {
	case "sha512":
		h = sha512.New()
	case "sha256":
		h = sha256.New()
	case "sha1":
		h = sha1.New()
	case "md5":
		h = md5.New()
	case "md4":
		h = md4.New()
	case DigestLegacyMD4:
		h = md4.New()
		h.Write(make([]byte, 4)) // a zero checksum seed
	default:
		return nil, fmt.Errorf("auth digest %q not supported", digest)
	}
	if _, err := io.WriteString(h, password); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(h, challenge); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}
