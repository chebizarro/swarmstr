// release-trust is release CI tooling. Private keys are read only by signing commands.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"metiq/internal/releasetrust"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	id := releasetrust.PinnedIdentity()
	if len(args) == 1 && args[0] == "check-pins" {
		if _, err := id.PublicKeys(); err != nil {
			return err
		}
		_, err := id.SparklePublicKey()
		return err
	}
	if len(args) != 4 || (args[0] != "appcast" && args[0] != "verify") {
		return errors.New("usage: release-trust check-pins | (appcast|verify) TAG COMMIT DIRECTORY")
	}
	dir, tag, commit := args[3], args[1], args[2]
	if commit == "" {
		return errors.New("expected commit is required")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(dir, "manifest.json.sig"))
	if err != nil {
		return err
	}
	m, err := id.Verify(raw, sig, tag, commit)
	if err != nil {
		return err
	}
	for _, a := range m.Artifacts {
		if err := m.VerifyAsset(dir, a.Name, a.OS, a.Arch, a.Component); err != nil {
			return err
		}
	}
	pub, err := id.SparklePublicKey()
	if err != nil {
		return err
	}
	var signer ed25519.PrivateKey
	if args[0] == "appcast" {
		signer, err = sparkleSigner(os.Getenv("METIQ_SPARKLE_PRIVATE_KEY"), pub)
		if err != nil {
			return err
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		name := "Metiq-" + tag + "-darwin-" + arch + ".dmg"
		out := filepath.Join(dir, "appcast-"+arch+".xml")
		if !manifestHasAsset(m, name) {
			// macOS can be omitted from a release (METIQ_RELEASE_MACOS off). The
			// signed manifest then lists no disk image, so no feed may exist.
			if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				return errors.New("Sparkle feed without a manifest disk image: " + out)
			}
			continue
		}
		if err := m.VerifyAsset(dir, name, "darwin", arch, "desktop"); err != nil {
			return err
		}
		payload, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		url := id.ReleasesURL() + "/download/" + tag + "/" + name
		if signer != nil {
			doc := appcast(tag, url, len(payload), ed25519.Sign(signer, payload))
			if err := os.WriteFile(out, doc, 0644); err != nil {
				return err
			}
		} else if err := verifyAppcast(out, tag, url, payload, pub); err != nil {
			return err
		}
	}
	return nil
}

func manifestHasAsset(m releasetrust.Manifest, name string) bool {
	for _, a := range m.Artifacts {
		if a.Name == name {
			return true
		}
	}
	return false
}

func sparkleSigner(secret string, pub ed25519.PublicKey) (ed25519.PrivateKey, error) {
	block, rest := pem.Decode([]byte(secret))
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("METIQ_SPARKLE_PRIVATE_KEY must contain an Ed25519 PKCS#8 private key PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	private, ok := key.(ed25519.PrivateKey)
	if err != nil || !ok || !pub.Equal(private.Public()) {
		return nil, errors.New("Sparkle signing key does not match the pinned public key")
	}
	return private, nil
}

const sparkleNS = "http://www.andymatuschak.org/xml-namespaces/sparkle"

func appcast(tag, url string, size int, sig []byte) []byte {
	// tag and URL come from validated release identity, not user-provided RSS text.
	// Numeric CFBundleVersion uses the core; prereleases have a separate feed.
	version := strings.SplitN(tag[1:], "-", 2)[0]
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:sparkle="%s">
  <channel>
    <title>Metiq</title>
    <item>
      <title>Metiq %s</title>
      <sparkle:version>%s</sparkle:version>
      <sparkle:shortVersionString>%s</sparkle:shortVersionString>
      <sparkle:minimumSystemVersion>15.0</sparkle:minimumSystemVersion>
      <enclosure url="%s" type="application/octet-stream" length="%s" sparkle:edSignature="%s"/>
    </item>
  </channel>
</rss>
`, sparkleNS, tag, version, version, url, strconv.Itoa(size), base64.StdEncoding.EncodeToString(sig))
}

func verifyAppcast(path, tag, url string, payload []byte, pub ed25519.PublicKey) error {
	doc, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var feed struct {
		Signature string `xml:"channel>item>enclosure"`
	}
	// Read the namespaced enclosure signature, then insist on the exact expected
	// feed bytes (including its URL, length, version and single enclosure).
	d := xml.NewDecoder(bytes.NewReader(doc))
	for {
		token, err := d.Token()
		if err != nil {
			break
		}
		if el, ok := token.(xml.StartElement); ok && el.Name.Local == "enclosure" {
			for _, a := range el.Attr {
				if a.Name.Space == sparkleNS && a.Name.Local == "edSignature" {
					feed.Signature = a.Value
				}
			}
		}
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(feed.Signature)
	if err != nil || !ed25519.Verify(pub, payload, sig) || !bytes.Equal(doc, appcast(tag, url, len(payload), sig)) {
		return errors.New("invalid Sparkle feed or enclosure signature: " + path)
	}
	return nil
}
