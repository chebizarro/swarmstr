package nipab

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math/bits"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/chacha20"
)

func derive(ikm, salt []byte, label string) []byte {
	b, err := hkdf.Key(sha256.New, ikm, salt, label, 32)
	if err != nil {
		panic(err)
	} // fixed RFC 5869 output length
	return b
}

func sharedKey(key *secp256k1.PrivateKey, peer nostr.PubKey) ([]byte, error) {
	pk, err := schnorr.ParsePubKey(peer[:])
	if err != nil {
		return nil, err
	}
	return secp256k1.GenerateSharedSecret(key, pk), nil // unhashed x-coordinate
}

func sas(shared, secret, sid []byte, source, target nostr.PubKey) (code [6]byte, transcript []byte) {
	input := derive(shared, secret, "nostr-pair-sas-v1")
	defer clear(input)
	var t [128]byte
	defer clear(t[:])
	copy(t[:32], sid)
	copy(t[32:64], source[:])
	copy(t[64:96], target[:])
	copy(t[96:], input)
	n := binary.BigEndian.Uint32(input) % 1000000
	for i := len(code) - 1; i >= 0; i-- {
		code[i] = '0' + byte(n%10)
		n /= 10
	}
	return code, derive(t[:], secret, "nostr-pair-transcript-v1")
}

const minContent = 132
const maxContent = 87472
const maxPlaintext = 65535

var errCiphertext = errors.New("invalid NIP-44 v2 pairing content")

// NIP-44 v2 framing over library primitives. The Nostr SDK's NIP-44
// API returns plaintext as an immutable string. Here the caller owns a
// wipeable frame, including its padding; no plaintext string is needed.
func seal(plain, key []byte) (string, error) {
	n := len(plain)
	if n < 1 || n > maxPlaintext {
		return "", errCiphertext
	}
	buf := make([]byte, 33+2+paddedLength(n)+32)
	buf[0] = 2
	rand.Read(buf[1:33])
	keys, err := hkdf.Expand(sha256.New, key, string(buf[1:33]), 76)
	if err != nil {
		return "", err
	}
	defer clear(keys)
	ciphertext := buf[33 : len(buf)-32]
	binary.BigEndian.PutUint16(ciphertext, uint16(n))
	copy(ciphertext[2:], plain)
	stream, err := chacha20.NewUnauthenticatedCipher(keys[:32], keys[32:44])
	if err != nil {
		clear(ciphertext)
		return "", err
	}
	stream.XORKeyStream(ciphertext, ciphertext)
	mac := hmac.New(sha256.New, keys[44:])
	mac.Write(buf[1 : len(buf)-32])
	mac.Sum(buf[:len(buf)-32])
	return base64.StdEncoding.EncodeToString(buf), nil
}

// open returns the complete decrypted frame and the plaintext sub-slice.
// The caller must clear the frame once it has finished using the plaintext.
func open(content string, key []byte) (frame, plain []byte, err error) {
	if len(content) < minContent || len(content) > maxContent || strings.ContainsAny(content, "\r\n") {
		return nil, nil, errCiphertext
	}
	buf, err := base64.StdEncoding.Strict().DecodeString(content)
	if err != nil || len(buf) < 99 || buf[0] != 2 {
		return nil, nil, errCiphertext
	}
	keys, err := hkdf.Expand(sha256.New, key, string(buf[1:33]), 76)
	if err != nil {
		return nil, nil, err
	}
	defer clear(keys)
	mac := hmac.New(sha256.New, keys[44:])
	mac.Write(buf[1 : len(buf)-32])
	if !hmac.Equal(mac.Sum(nil), buf[len(buf)-32:]) {
		return nil, nil, errCiphertext
	}
	stream, err := chacha20.NewUnauthenticatedCipher(keys[:32], keys[32:44])
	if err != nil {
		return nil, nil, err
	}
	frame = buf[33 : len(buf)-32]
	stream.XORKeyStream(frame, frame)
	n := int(binary.BigEndian.Uint16(frame))
	if n < 1 || n > len(frame)-2 || len(frame) != 2+paddedLength(n) {
		clear(frame)
		return nil, nil, errCiphertext
	}
	return frame, frame[2 : 2+n], nil
}

func paddedLength(n int) int {
	if n <= 32 {
		return 32
	}
	chunk := max(32, (1<<bits.Len(uint(n-1)))/8)
	return ((n-1)/chunk + 1) * chunk
}
