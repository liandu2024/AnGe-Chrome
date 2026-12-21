package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	sealFileName   = "seal.key"
	sealFilePrefix = "ange-seal-v1:"
	sealKeyBytes   = 32
	gcmNonceBytes  = 12
	cipherVersion  = "v1."
	apiKeyAADPref  = "ange-chrome-apikey-v1:"
	apiKeySubDom   = "ange-chrome-apikey-aes256gcm-v1"
)

var (
	ErrDataDirUnwritable = errors.New("data directory is not writable")
	ErrSealKeyCorrupt    = errors.New("seal.key is corrupt or unreadable")
	ErrUnsealFailed      = errors.New("failed to decrypt or authenticate sealed secret")
)

// Sealer holds the 256-bit local master key used to derive subkeys and seal API key secrets at rest.
type Sealer struct {
	masterKey [sealKeyBytes]byte
	aead      cipher.AEAD
}

// NewSealerFromKey constructs a Sealer from an explicit 32-byte master key.
func NewSealerFromKey(raw []byte) (*Sealer, error) {
	if len(raw) != sealKeyBytes {
		return nil, fmt.Errorf("%w: expected %d bytes, got %d", ErrSealKeyCorrupt, sealKeyBytes, len(raw))
	}
	var mk [sealKeyBytes]byte
	copy(mk[:], raw)

	subKey := deriveHMAC(mk[:], apiKeySubDom)
	block, err := aes.NewCipher(subKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{
		masterKey: mk,
		aead:      aead,
	}, nil
}

// NewEphemeralSealer creates an in-memory CSPRNG Sealer (used in Stateless mode and unit tests).
func NewEphemeralSealer() (*Sealer, error) {
	var mk [sealKeyBytes]byte
	if _, err := rand.Read(mk[:]); err != nil {
		return nil, err
	}
	return NewSealerFromKey(mk[:])
}

// EnsureWritableDir verifies that dataDir exists and is writable by the current UID/GID.
// When unwritable (OD-2 Fail-Fast), it returns an actionable error instructing how to fix host ownership.
func EnsureWritableDir(dataDir string) error {
	cleanDir := strings.TrimSpace(dataDir)
	if cleanDir == "" {
		return fmt.Errorf("%w: ANGE_CHROME_DATA_DIR is empty", ErrDataDirUnwritable)
	}
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return wrapDataDirErr(cleanDir, err)
	}
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	probePath := filepath.Join(cleanDir, ".write-probe-"+hex.EncodeToString(suffix[:]))
	f, err := os.OpenFile(probePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return wrapDataDirErr(cleanDir, err)
	}
	_ = f.Close()
	_ = os.Remove(probePath)
	return nil
}

func wrapDataDirErr(dir string, cause error) error {
	return fmt.Errorf(
		"%w (%s: %v); fix permissions on host with: mkdir -p ./data/gateway && chown 65534:65534 ./data/gateway && chmod 700 ./data/gateway (or set ANGE_CHROME_STATELESS=true)",
		ErrDataDirUnwritable,
		dir,
		cause,
	)
}

// LoadOrCreateSealer loads <dataDir>/seal.key if present (never overwriting an existing file),
// or atomically creates a new 32-byte CSPRNG seal.key with 0600 permissions on first boot.
func LoadOrCreateSealer(dataDir string) (*Sealer, error) {
	if err := EnsureWritableDir(dataDir); err != nil {
		return nil, err
	}
	keyPath := filepath.Join(dataDir, sealFileName)

	if _, statErr := os.Stat(keyPath); statErr == nil {
		return loadExistingSealer(keyPath)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrSealKeyCorrupt, keyPath, statErr)
	}

	var mk [sealKeyBytes]byte
	if _, err := rand.Read(mk[:]); err != nil {
		return nil, fmt.Errorf("generate seal.key random bytes: %w", err)
	}
	encoded := sealFilePrefix + base64.RawURLEncoding.EncodeToString(mk[:]) + "\n"

	// Create exclusively so concurrent startups or existing files can never be overwritten.
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return loadExistingSealer(keyPath)
		}
		return nil, wrapDataDirErr(dataDir, err)
	}
	if _, wErr := f.WriteString(encoded); wErr != nil {
		_ = f.Close()
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("write seal.key: %w", wErr)
	}
	if sErr := f.Sync(); sErr != nil {
		_ = f.Close()
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("fsync seal.key: %w", sErr)
	}
	if cErr := f.Close(); cErr != nil {
		return nil, fmt.Errorf("close seal.key: %w", cErr)
	}
	syncDirBestEffort(dataDir)
	return NewSealerFromKey(mk[:])
}

func loadExistingSealer(keyPath string) (*Sealer, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %v", ErrSealKeyCorrupt, keyPath, err)
	}
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, sealFilePrefix) {
		b64 := strings.TrimPrefix(text, sealFilePrefix)
		decoded, decErr := base64.RawURLEncoding.DecodeString(b64)
		if decErr != nil {
			return nil, fmt.Errorf("%w: invalid base64 payload in %s", ErrSealKeyCorrupt, keyPath)
		}
		return NewSealerFromKey(decoded)
	}
	if len(raw) == sealKeyBytes {
		return NewSealerFromKey(raw)
	}
	return nil, fmt.Errorf("%w: unrecognized format in %s (refusing to overwrite existing seal.key)", ErrSealKeyCorrupt, keyPath)
}

// DeriveSubkey derives a domain-separated 32-byte key via HMAC-SHA256.
func (s *Sealer) DeriveSubkey(domain string) []byte {
	return deriveHMAC(s.masterKey[:], domain)
}

// DeriveSubkeyHex derives a domain-separated 64-char hex secret suitable for string-based session signers.
func (s *Sealer) DeriveSubkeyHex(domain string) string {
	return hex.EncodeToString(s.DeriveSubkey(domain))
}

// Seal encrypts plaintext under AES-256-GCM with a random 12-byte nonce and explicit AAD.
func (s *Sealer) Seal(plaintext, aad []byte) (string, error) {
	var nonce [gcmNonceBytes]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	ct := s.aead.Seal(nil, nonce[:], plaintext, aad)
	return cipherVersion +
		base64.RawURLEncoding.EncodeToString(nonce[:]) + "." +
		base64.RawURLEncoding.EncodeToString(ct), nil
}

// Unseal verifies AAD and decrypts a Seal() string back into plaintext bytes.
func (s *Sealer) Unseal(ciphertextB64 string, aad []byte) ([]byte, error) {
	if !strings.HasPrefix(ciphertextB64, cipherVersion) {
		return nil, ErrUnsealFailed
	}
	rest := strings.TrimPrefix(ciphertextB64, cipherVersion)
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot >= len(rest)-1 {
		return nil, ErrUnsealFailed
	}
	nonce, err := base64.RawURLEncoding.DecodeString(rest[:dot])
	if err != nil || len(nonce) != gcmNonceBytes {
		return nil, ErrUnsealFailed
	}
	ct, err := base64.RawURLEncoding.DecodeString(rest[dot+1:])
	if err != nil || len(ct) < s.aead.Overhead() {
		return nil, ErrUnsealFailed
	}
	pt, err := s.aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, ErrUnsealFailed
	}
	return pt, nil
}

// SealAPIKey binds plaintext API key secret to keyID as AAD to prevent cross-row ciphertext transplant.
func (s *Sealer) SealAPIKey(plainKey, keyID string) (string, error) {
	if keyID == "" {
		return "", errors.New("keyID must not be empty")
	}
	return s.Seal([]byte(plainKey), []byte(apiKeyAADPref+keyID))
}

// UnsealAPIKey decrypts a sealed API key while enforcing keyID AAD match.
func (s *Sealer) UnsealAPIKey(sealed, keyID string) (string, error) {
	if keyID == "" {
		return "", ErrUnsealFailed
	}
	pt, err := s.Unseal(sealed, []byte(apiKeyAADPref+keyID))
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func deriveHMAC(key []byte, domain string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(domain))
	return mac.Sum(nil)
}

func syncDirBestEffort(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
