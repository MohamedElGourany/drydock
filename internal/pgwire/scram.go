package pgwire

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	_ "crypto/sha512" // for certificates signed with SHA-384 and SHA-512
)

const (
	scramSHA256     = "SCRAM-SHA-256"
	scramSHA256Plus = "SCRAM-SHA-256-PLUS"
	// maxIterations keeps a server from making the client compute for hours.
	maxIterations = 10_000_000
)

// scram is the client side of SCRAM-SHA-256, RFC 5802 and RFC 7677. The client
// proves that it knows the password without sending it, and the server proves
// that it knows it too.
type scram struct {
	mechanism string
	password  string
	nonce     string
	// header is the GS2 header. It tells the server which binding is used, or
	// that the client could have used one, so that nobody in between can remove
	// the stronger mechanism from the server's list unnoticed.
	header  string
	binding []byte

	firstBare       string
	serverSignature []byte
}

// newScram picks the mechanism. binding is empty without TLS.
func newScram(offered []string, password Secret, binding []byte, mode string) (*scram, error) {
	has := func(name string) bool {
		for _, m := range offered {
			if m == name {
				return true
			}
		}
		return false
	}
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	s := &scram{password: normalizePassword(string(password)), nonce: base64.StdEncoding.EncodeToString(raw)}
	switch {
	case len(binding) > 0 && mode != "disable" && has(scramSHA256Plus):
		s.mechanism, s.header, s.binding = scramSHA256Plus, "p=tls-server-end-point,,", binding
	case mode == "require":
		return nil, errors.New("channel binding is required, but not possible with this server or connection")
	case !has(scramSHA256):
		return nil, fmt.Errorf("the server offers no login method that is supported, only %s", strings.Join(offered, ", "))
	case len(binding) > 0 && mode != "disable":
		s.mechanism, s.header = scramSHA256, "y,,"
	default:
		s.mechanism, s.header = scramSHA256, "n,,"
	}
	return s, nil
}

func (s *scram) first() []byte {
	// The user name was sent in the startup message, and Postgres ignores this one.
	s.firstBare = "n=,r=" + s.nonce
	return []byte(s.header + s.firstBare)
}

func (s *scram) final(serverFirst []byte) ([]byte, error) {
	bad := errors.New("the server's SCRAM challenge is not valid")
	fields := strings.Split(string(serverFirst), ",")
	if len(fields) < 3 || !strings.HasPrefix(fields[0], "r=") || !strings.HasPrefix(fields[1], "s=") || !strings.HasPrefix(fields[2], "i=") {
		return nil, bad
	}
	nonce := fields[0][2:]
	if !strings.HasPrefix(nonce, s.nonce) || len(nonce) == len(s.nonce) {
		return nil, errors.New("the server's SCRAM nonce does not extend ours")
	}
	salt, err := base64.StdEncoding.DecodeString(fields[1][2:])
	if err != nil {
		return nil, bad
	}
	iterations, err := strconv.Atoi(fields[2][2:])
	if err != nil || iterations < 1 || iterations > maxIterations {
		return nil, bad
	}
	salted, err := pbkdf2.Key(sha256.New, s.password, salt, iterations, sha256.Size)
	if err != nil {
		return nil, err
	}
	bound := append([]byte(s.header), s.binding...)
	withoutProof := "c=" + base64.StdEncoding.EncodeToString(bound) + ",r=" + nonce
	message := s.firstBare + "," + string(serverFirst) + "," + withoutProof

	clientKey := mac(salted, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	signature := mac(storedKey[:], message)
	proof := make([]byte, len(clientKey))
	subtle.XORBytes(proof, clientKey, signature)
	s.serverSignature = mac(mac(salted, "Server Key"), message)
	return []byte(withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof)), nil
}

// verify checks the server's proof. Without this, anyone could play the server.
func (s *scram) verify(serverFinal []byte) error {
	if reason, failed := bytes.CutPrefix(serverFinal, []byte("e=")); failed {
		return fmt.Errorf("the server refused the login: %q", reason)
	}
	encoded, ok := bytes.CutPrefix(serverFinal, []byte("v="))
	if ok {
		got, err := base64.StdEncoding.DecodeString(string(encoded))
		if err == nil && len(s.serverSignature) > 0 && hmac.Equal(got, s.serverSignature) {
			return nil
		}
	}
	return errors.New("the server could not prove that it knows the password")
}

func mac(key []byte, message string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(message))
	return h.Sum(nil)
}

// normalizePassword is the part of SASLprep that needs no Unicode tables: odd
// spaces become plain ones, and invisible characters disappear. The rest of it,
// NFKC, is not in the standard library, so a password with, say, a ligature or a
// decomposed accent is refused by the server.
func normalizePassword(password string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == 0xA0, r == 0x1680, r >= 0x2000 && r <= 0x200A, r == 0x202F, r == 0x205F, r == 0x3000:
			return ' '
		case r == 0xAD, r == 0x34F, r == 0x1806, r >= 0x180B && r <= 0x180D, r >= 0x200B && r <= 0x200D,
			r == 0x2060, r >= 0xFE00 && r <= 0xFE0F, r == 0xFEFF:
			return -1
		}
		return r
	}, password)
}

// endpointBinding is the tls-server-end-point channel binding of RFC 5929: a hash
// of the server's certificate. Someone in the middle has another certificate, so
// the proof of the client does not work for the real server.
func endpointBinding(state tls.ConnectionState) []byte {
	if len(state.PeerCertificates) == 0 {
		return nil
	}
	cert := state.PeerCertificates[0]
	var hash crypto.Hash
	switch cert.SignatureAlgorithm {
	// The RFC replaces MD5 and SHA-1 with SHA-256.
	case x509.MD5WithRSA, x509.SHA1WithRSA, x509.ECDSAWithSHA1,
		x509.SHA256WithRSA, x509.ECDSAWithSHA256, x509.SHA256WithRSAPSS:
		hash = crypto.SHA256
	case x509.SHA384WithRSA, x509.ECDSAWithSHA384, x509.SHA384WithRSAPSS:
		hash = crypto.SHA384
	case x509.SHA512WithRSA, x509.ECDSAWithSHA512, x509.SHA512WithRSAPSS:
		hash = crypto.SHA512
	default:
		return nil // Ed25519 names no hash, and the RFC leaves this case open.
	}
	h := hash.New()
	h.Write(cert.Raw)
	return h.Sum(nil)
}
