// Package releasetrust verifies release metadata and payloads before installation.
package releasetrust

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// release-identity.json is filled by the release owner before the first signed release.
//
//go:embed release-identity.json
var pinned []byte

type Identity struct {
	Repository                  string   `json:"repository"`
	RSAKeys                     []string `json:"rsa_public_keys"`
	SparkleKey                  string   `json:"sparkle_public_key"`
	MacOSTeamID                 string   `json:"macos_team_id"`
	MacOSHelperIdentifierPrefix string   `json:"macos_helper_identifier_prefix"`
}

func PinnedIdentity() Identity {
	var identity Identity
	if err := json.Unmarshal(pinned, &identity); err != nil {
		panic(err)
	}
	return identity
}

func (i Identity) ReleasesURL() string { return "https://github.com/" + i.Repository + "/releases" }

func (i Identity) SparklePublicKey() (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(i.SparkleKey)
	if err != nil || len(key) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(key) != i.SparkleKey {
		return nil, errors.New("missing or invalid pinned Sparkle public key")
	}
	return ed25519.PublicKey(key), nil
}

func (i Identity) PublicKeys() ([]*rsa.PublicKey, error) {
	if len(i.RSAKeys) == 0 {
		return nil, errors.New("no pinned production RSA release keys")
	}
	var keys []*rsa.PublicKey
	for _, raw := range i.RSAKeys {
		block, rest := pem.Decode([]byte(raw))
		if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
			return nil, errors.New("expected RSA SPKI public key PEM")
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		pub, ok := key.(*rsa.PublicKey)
		if err != nil || !ok || pub.N.BitLen() < 2048 {
			return nil, errors.New("invalid pinned RSA public key (minimum 2048 bits)")
		}
		keys = append(keys, pub)
	}
	return keys, nil
}

type Manifest struct {
	Schema    int        `json:"schema_version"`
	Tag       string     `json:"tag"`
	Commit    string     `json:"commit"`
	Artifacts []Artifact `json:"artifacts"`
}

type Artifact struct {
	Name      string `json:"name"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Component string `json:"component"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
}

var (
	tagPattern    = regexp.MustCompile(`^v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)(-(alpha|beta|rc)\.(0|[1-9][0-9]*))?$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	namePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	devicePattern = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)
)

// ValidTag reports whether tag is a supported release version.
func ValidTag(tag string) bool {
	return len("metiq-desktop--1.aarch64.rpm")+len(tag)-1 <= 255 && tagPattern.MatchString(tag)
}

// Verify authenticates the exact bytes then checks the schema and requested identity.
// expectedCommit can be empty for installers; the publisher must supply it.
func (i Identity) Verify(raw, sig []byte, expectedTag, expectedCommit string) (Manifest, error) {
	keys, err := i.PublicKeys()
	if err != nil {
		return Manifest{}, err
	}
	digest := sha256.Sum256(raw)
	for _, key := range keys {
		if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) == nil {
			return decode(raw, expectedTag, expectedCommit)
		}
	}
	return Manifest{}, errors.New("bad release manifest signature")
}

// object checks exact, case-sensitive fields and rejects duplicate JSON members.
func object(raw []byte, fields ...string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	values := make(map[string]json.RawMessage)
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		key := t.(string)
		if _, seen := values[key]; seen {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		values[key] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after JSON object")
	}
	if len(fields) != len(values) {
		return nil, errors.New("unexpected JSON fields")
	}
	for _, key := range fields {
		if _, ok := values[key]; !ok {
			return nil, fmt.Errorf("missing field %q", key)
		}
	}
	return values, nil
}

func decode(raw []byte, tag, commit string) (Manifest, error) {
	var m Manifest
	root, err := object(raw, "schema_version", "tag", "commit", "artifacts")
	if err != nil {
		return m, err
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(root["artifacts"], &entries); err != nil {
		return m, err
	}
	for _, entry := range entries {
		if _, err := object(entry, "name", "os", "arch", "component", "size", "sha256"); err != nil {
			return m, err
		}
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	if m.Schema != 1 || !ValidTag(m.Tag) || m.Tag != tag || !commitPattern.MatchString(m.Commit) || (commit != "" && m.Commit != commit) || len(m.Artifacts) == 0 {
		return Manifest{}, errors.New("unexpected manifest schema, tag, commit or empty artifact list")
	}
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		name := strings.ToLower(a.Name)
		if !namePattern.MatchString(a.Name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") || devicePattern.MatchString(name) ||
			seen[name] || a.Size <= 0 || !digestPattern.MatchString(a.SHA256) ||
			(a.OS != "linux" && a.OS != "darwin" && a.OS != "windows") ||
			(a.Arch != "amd64" && a.Arch != "arm64") || (a.Component != "cli-daemon" && a.Component != "desktop") {
			return Manifest{}, fmt.Errorf("invalid or duplicate release artifact %q", a.Name)
		}
		seen[name] = true
	}
	return m, nil
}

func (m Manifest) VerifyAsset(dir, name, osName, arch, component string) error {
	for _, a := range m.Artifacts {
		if a.Name != name {
			continue
		}
		if a.OS != osName || a.Arch != arch || a.Component != component {
			return fmt.Errorf("unexpected target for %q", name)
		}
		info, err := os.Lstat(filepath.Join(dir, a.Name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != a.Size {
			return fmt.Errorf("file type or size mismatch for %q", name)
		}
		f, err := os.Open(filepath.Join(dir, a.Name))
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return err
		}
		if n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
			return fmt.Errorf("size or checksum mismatch for %q", name)
		}
		return nil
	}
	return fmt.Errorf("missing artifact %q", name)
}

// CheckUpgrade is the network-install policy. Empty installed means a fresh install,
// not an unknown installed version. No caller-controlled downgrade switch is accepted.
func (m Manifest) CheckUpgrade(installed string) error {
	if installed == "" {
		return nil
	}
	return m.checkVersion(installed, false)
}

// CheckLocalRollback is for 8.4's retained local generation only. The caller must
// read retainedTag from protected local state after explicit user authorization,
// reverify the retained bytes, and must never use this path for downloaded assets.
func (m Manifest) CheckLocalRollback(installed, retainedTag string) error {
	if retainedTag != m.Tag {
		return errors.New("release is not the retained generation")
	}
	return m.checkVersion(installed, true)
}

func (m Manifest) checkVersion(installed string, rollback bool) error {
	compare, err := CompareTags(m.Tag, installed)
	if err != nil {
		return err
	}
	if (!rollback && compare < 0) || (rollback && compare >= 0) {
		return errors.New("release version rejected by downgrade/rollback policy")
	}
	return nil
}

// CompareTags compares release versions without granting install authority.
func CompareTags(left, right string) (int, error) {
	candidate, base := tagPattern.FindStringSubmatch(left), tagPattern.FindStringSubmatch(right)
	if candidate == nil || base == nil {
		return 0, errors.New("unknown release version")
	}
	compare := 0
	for _, idx := range []int{1, 2, 3, 5, 6} {
		a, b := candidate[idx], base[idx]
		if idx == 5 && (a == "" || b == "") {
			if a == "" {
				a = "stable"
			}
			if b == "" {
				b = "stable"
			}
		}
		if idx != 5 && len(a) != len(b) {
			compare = len(a) - len(b)
		} else {
			compare = strings.Compare(a, b)
		}
		if compare != 0 {
			break
		}
	}
	return compare, nil
}
