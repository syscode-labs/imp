package sandboxgateway

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Token supplies a fresh test bearer for the gateway RPC fixtures.
func Token(key []byte, uid, namespace, vm string) string {
	token, err := IssueSession(key, uid, namespace, vm, "test-vm", time.Now().Add(15*time.Minute))
	if err != nil {
		panic(err)
	}
	return token
}

func TestVerifyRequiresScopedExpiringHS256(t *testing.T) {
	key := []byte("test-signing-key")
	claims := sessionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: "uid", Audience: jwt.ClaimStrings{sessionAudience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		},
		Namespace: "ns", VMName: "vm",
	}
	check := func(c sessionClaims, method jwt.SigningMethod, valid bool) {
		t.Helper()
		signed, err := jwt.NewWithClaims(method, c).SignedString(key)
		require.NoError(t, err)
		assert.Equal(t, valid, Verify(key, "uid", "ns", "vm", signed))
	}
	check(claims, jwt.SigningMethodHS256, false) // old session without VM UID
	claims.VMUID = "test-vm"
	check(claims, jwt.SigningMethodHS256, true)
	check(claims, jwt.SigningMethodHS512, false)
	other := claims
	other.Audience = jwt.ClaimStrings{"other"}
	check(other, jwt.SigningMethodHS256, false)
	claims.ExpiresAt = nil
	check(claims, jwt.SigningMethodHS256, false)
	assert.False(t, Verify(key, "uid", "ns", "vm", GuestToken(key, "uid", "ns", "vm")))
}

func TestVerify(t *testing.T) {
	token := Token([]byte("k"), "uid", "ns", "vm")
	assert.True(t, Verify([]byte("k"), "uid", "ns", "vm", token))
	assert.False(t, Verify([]byte("k"), "uid", "ns", "vm", "deadbeef"))
	assert.False(t, Verify([]byte("k"), "uid", "other", "vm", token))
	assert.False(t, Verify([]byte("k"), "other", "ns", "vm", token))
	assert.False(t, Verify([]byte("k"), "uid", "ns", "other", token))
	assert.False(t, Verify([]byte("other"), "uid", "ns", "vm", token))
}

func TestGuestToken_isDistinctFromSessionToken(t *testing.T) {
	key := []byte("k")
	session := Token(key, "uid", "ns", "vm")
	guest := GuestToken(key, "uid", "ns", "vm")
	assert.NotEqual(t, session, guest)
	assert.NotEqual(t, guest, GuestToken(key, "uid", "ns", "other-vm"))
}

func TestVSOCKPath(t *testing.T) {
	assert.Equal(t,
		"/run/imp/sockets/team-a-sb1.vsock",
		VSOCKPath(SocketDirDefault, "team-a", "sb1"))
	assert.Equal(t,
		"/data/ns-vm.vsock",
		VSOCKPath("/data", "ns", "vm"))
}

func TestSessionExpiryBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := []byte("unit-test-key")
		token := Token(key, "uid", "ns", "vm")
		guest := GuestToken(key, "uid", "ns", "vm")
		time.Sleep(15*time.Minute - time.Second)
		assert.True(t, Verify(key, "uid", "ns", "vm", token))
		time.Sleep(time.Second)
		assert.False(t, Verify(key, "uid", "ns", "vm", token), "expired session accepted at deadline")
		assert.Equal(t, guest, GuestToken(key, "uid", "ns", "vm"))
	})
}
