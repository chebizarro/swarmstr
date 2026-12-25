package catalog

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
)

var revisionKey = sync.OnceValue(func() [32]byte {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		panic(err)
	}
	return key
})

// Revision identifies the exact server-side choice a client saw, without
// exposing source credentials. A daemon restart invalidates outstanding choices.
func Revision(domain string, choice any) string {
	wire, err := json.Marshal(choice)
	if err != nil {
		return ""
	}
	key := revisionKey()
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(domain))
	mac.Write([]byte{0})
	mac.Write(wire)
	return hex.EncodeToString(mac.Sum(nil))
}
