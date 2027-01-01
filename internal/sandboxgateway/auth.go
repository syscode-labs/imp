// Package sandboxgateway authenticates sandbox sessions and proxies guest RPCs.
package sandboxgateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const sessionAudience = "imp-sandbox-gateway"

type sessionClaims struct {
	jwt.RegisteredClaims
	Namespace string `json:"namespace"`
	VMName    string `json:"vm"`
}

// IssueSession signs the full VM scope and the session deadline. This
// bearer is independent of the long-lived guest control credential.
func IssueSession(key []byte, uid, namespace, vmName string, expires time.Time) (string, error) {
	if len(key) == 0 || uid == "" || namespace == "" || vmName == "" || expires.IsZero() {
		return "", errors.New("session requires a signing key, sandbox identity, VM and expiry")
	}
	claims := sessionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: uid, Audience: jwt.ClaimStrings{sessionAudience},
			ExpiresAt: jwt.NewNumericDate(expires),
		},
		Namespace: namespace, VMName: vmName,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
}

// SessionExpiry returns a verified deadline only for an unexpired session
// bound to this sandbox and VM. Unsigned or legacy credentials fail closed.
func SessionExpiry(key []byte, uid, namespace, vmName, presented string) (time.Time, bool) {
	if len(key) == 0 || uid == "" || namespace == "" || vmName == "" {
		return time.Time{}, false
	}
	var claims sessionClaims
	token, err := jwt.ParseWithClaims(presented, &claims, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(), jwt.WithAudience(sessionAudience), jwt.WithSubject(uid))
	if err != nil || !token.Valid || claims.Namespace != namespace || claims.VMName != vmName {
		return time.Time{}, false
	}
	return claims.ExpiresAt.Time, true
}

// Verify authenticates the bearer at the start of each RPC.
func Verify(key []byte, uid, namespace, vmName, presented string) bool {
	_, ok := SessionExpiry(key, uid, namespace, vmName, presented)
	return ok
}

// GuestToken derives the control token presented by the gateway to the guest.
// It uses a separate HMAC domain from the client session token so either token
// cannot be replayed at the other authentication boundary.
func GuestToken(clusterKey []byte, sandboxUID, namespace, vmName string) string {
	mac := hmac.New(sha256.New, clusterKey)
	mac.Write([]byte("guest:" + sandboxUID + "\x00" + namespace + "\x00" + vmName))
	return hex.EncodeToString(mac.Sum(nil))
}
