package releasetrust

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func key(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&private.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return private, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func sign(t *testing.T, private *rsa.PrivateKey, raw []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(raw)
	sig, err := rsa.SignPKCS1v15(rand.Reader, private, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestReleaseManifestBadSignature(t *testing.T) {
	private, pub := key(t)
	_, old := key(t)
	id := Identity{RSAKeys: []string{old, pub}}
	tag := "v1.2.3"
	commit := strings.Repeat("1", 40)
	const name = "metiq-v1.2.3-linux-arm64.tar.gz"
	m := Manifest{Schema: 1, Tag: tag, Commit: commit, Artifacts: []Artifact{
		{Name: name, OS: "linux", Arch: "arm64", Component: "cli-daemon", Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	}}
	valid, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	sig := sign(t, private, valid)
	verified, err := id.Verify(valid, sig, tag, commit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := id.Verify(append(append([]byte{}, valid...), '\n'), sig, tag, commit); err == nil {
		t.Fatal("accepted modified exact bytes")
	}
	if _, err := (Identity{}).Verify(valid, sig, tag, commit); err == nil {
		t.Fatal("accepted with no pins")
	}
	if _, err := (Identity{RSAKeys: []string{old}}).Verify(valid, sig, tag, commit); err == nil {
		t.Fatal("accepted untrusted signer")
	}
	if _, err := id.Verify(valid, sig, "v1.2.4", commit); err == nil {
		t.Fatal("accepted wrong tag")
	}
	if _, err := id.Verify(valid, sig, tag, strings.Repeat("2", 40)); err == nil {
		t.Fatal("accepted wrong commit")
	}
	for _, input := range []string{
		strings.Replace(string(valid), name, "../evil", 1),
		strings.Replace(string(valid), name, "NUL.zip", 1),
		strings.Replace(string(valid), "schema_version", "Schema_version", 1),
		strings.Replace(string(valid), `"schema_version":1`, `"schema_version":1,"schema_version":1`, 1),
		strings.Replace(string(valid), `"artifacts":[`, `"artifacts":[],"ignored":[`, 1),
		strings.Replace(string(valid), validArtifact(t, m.Artifacts[0]), validArtifact(t, m.Artifacts[0])+","+validArtifact(t, m.Artifacts[0]), 1),
	} {
		raw := []byte(input)
		if _, err := id.Verify(raw, sign(t, private, raw), tag, commit); err == nil {
			t.Fatalf("accepted invalid signed manifest: %s", input)
		}
	}
	dir := t.TempDir()
	if err := verified.VerifyAsset(dir, name, "linux", "arm64", "cli-daemon"); err == nil {
		t.Fatal("accepted missing file")
	}
	if err := verified.VerifyAsset(dir, "missing", "linux", "arm64", "cli-daemon"); err == nil {
		t.Fatal("accepted missing entry")
	}
	for _, content := range []string{"abc", "ab", "xyz"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		err := verified.VerifyAsset(dir, name, "linux", "arm64", "cli-daemon")
		if (err == nil) != (content == "abc") {
			t.Fatalf("artifact bytes %q: %v", content, err)
		}
	}
	// A real OpenSSL verification is required by the Unix installation path.
	for filename, data := range map[string][]byte{"manifest": valid, "signature": sig, "pub.pem": []byte(pub)} {
		if err := os.WriteFile(filepath.Join(dir, filename), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("openssl", "dgst", "-sha256", "-verify", "pub.pem", "-signature", "signature", "manifest")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("OpenSSL interoperability: %v: %s", err, out)
	}
}

func validArtifact(t *testing.T, a Artifact) string {
	t.Helper()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestReleaseVersionPolicy(t *testing.T) {
	m := Manifest{Tag: "v1.2.3-rc.10"}
	for _, v := range []string{"", "v1.2.3-rc.9", "v1.2.3-beta.99", "v1.2.3-rc.10", "v1.2.2", "v1.1.99"} {
		if err := m.CheckUpgrade(v); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	for _, v := range []string{"v1.2.3", "v1.2.3-rc.11", "v1.2.3-rc.1000000000000000000000", "v1.2.4", "unknown"} {
		if err := m.CheckUpgrade(v); err == nil {
			t.Errorf("accepted %s", v)
		}
	}
	if err := m.CheckLocalRollback("v1.2.3", "v1.2.3-rc.10"); err != nil {
		t.Fatal(err)
	}
	if err := m.CheckLocalRollback("v1.2.3", "v1.2.3-rc.9"); err == nil {
		t.Fatal("accepted unretained rollback")
	}
}
