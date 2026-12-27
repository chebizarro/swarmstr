package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestSparkleAppcast(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	secret := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if _, err := sparkleSigner("", pub); err == nil {
		t.Fatal("accepted missing secret")
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sparkleSigner(secret, other); err == nil {
		t.Fatal("accepted wrong signer")
	}
	signer, err := sparkleSigner(secret, pub)
	if err != nil {
		t.Fatal(err)
	}
	tag, url := "v1.2.3", "https://example.invalid/Metiq.dmg"
	payload := []byte("final notarized DMG fixture")
	file := filepath.Join(t.TempDir(), "appcast.xml")
	sig := ed25519.Sign(signer, payload)
	if err := os.WriteFile(file, appcast(tag, url, len(payload), sig), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyAppcast(file, tag, url, payload, pub); err != nil {
		t.Fatal(err)
	}
	if err := verifyAppcast(file, tag, url+"-changed", payload, pub); err == nil {
		t.Fatal("accepted wrong URL")
	}
	payload[0] ^= 1
	if err := verifyAppcast(file, tag, url, payload, pub); err == nil {
		t.Fatal("accepted changed DMG")
	}
}
