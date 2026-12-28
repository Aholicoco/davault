package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/hkdf"
)

const (
	SaltLen           = 16
	KeyLen            = 32
	NonceLen          = 12
	keyCheckPlaintext = "davault-key-check-v1"
	secretKeyInfo     = "davault-secret-v1"
	sentinelKeyInfo   = "davault-sentinel-v1"
	manifestKeyInfo   = "davault-manifest-v1"

	ManifestMagic      = "DVM1"
	ManifestVersion    = uint16(1)
	ManifestHeaderSize = 4 + 2 + 2 + SaltLen + NonceLen // 36 bytes

	CompressionNone = "none"
	CompressionZstd = "zstd"
)

var incompressibleExts = map[string]struct{}{
	".jpg": {}, ".jpeg": {}, ".png": {}, ".webp": {}, ".heic": {}, ".gif": {},
	".mp4": {}, ".mkv": {}, ".mov": {}, ".avi": {}, ".webm": {},
	".mp3": {}, ".flac": {}, ".aac": {}, ".ogg": {}, ".m4a": {},
	".zip": {}, ".gz": {}, ".bz2": {}, ".xz": {}, ".7z": {}, ".rar": {}, ".zst": {},
	".pdf": {}, ".woff2": {}, ".woff": {},
}

// Cipher provides Argon2id key derivation, HKDF per-object subkeys, AES-256-GCM AEAD, and Zstd smart compression.
type Cipher struct {
	mu        sync.RWMutex
	masterKey []byte
	salt      []byte
}

// DeriveMasterKey derives a 32-byte key from password and salt using Argon2id.
func DeriveMasterKey(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 4, KeyLen)
}

// NewCipher constructs a Cipher from a master password and optional 16-byte salt.
// If salt is nil or empty, a cryptographically random 16-byte salt is generated.
func NewCipher(password string, salt []byte) (*Cipher, error) {
	if password == "" {
		return nil, errors.New("master password must not be empty")
	}
	var s []byte
	if len(salt) == 0 {
		s = make([]byte, SaltLen)
		if _, err := io.ReadFull(rand.Reader, s); err != nil {
			return nil, fmt.Errorf("generate salt: %w", err)
		}
	} else {
		if len(salt) != SaltLen {
			return nil, fmt.Errorf("invalid salt length %d, expected %d", len(salt), SaltLen)
		}
		s = make([]byte, SaltLen)
		copy(s, salt)
	}
	return &Cipher{
		masterKey: DeriveMasterKey(password, s),
		salt:      s,
	}, nil
}

// Salt returns a copy of the KDF salt.
func (c *Cipher) Salt() []byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]byte, len(c.salt))
	copy(out, c.salt)
	return out
}

// Adopt atomically replaces this Cipher's masterKey and salt with those from other.
// Used during bare-metal recovery to align the running server with a recovered manifest's salt.
func (c *Cipher) Adopt(other *Cipher) {
	if other == nil || c == other {
		return
	}
	other.mu.RLock()
	newKey := make([]byte, len(other.masterKey))
	copy(newKey, other.masterKey)
	newSalt := make([]byte, len(other.salt))
	copy(newSalt, other.salt)
	other.mu.RUnlock()

	c.mu.Lock()
	c.masterKey = newKey
	c.salt = newSalt
	c.mu.Unlock()
}

func (c *Cipher) deriveSubkey(info string) ([]byte, error) {
	c.mu.RLock()
	mk := make([]byte, len(c.masterKey))
	copy(mk, c.masterKey)
	sl := make([]byte, len(c.salt))
	copy(sl, c.salt)
	c.mu.RUnlock()

	r := hkdf.New(sha256.New, mk, sl, []byte(info))
	key := make([]byte, KeyLen)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, fmt.Errorf("hkdf derive %q: %w", info, err)
	}
	return key, nil
}

// DeriveObjectKey derives a unique 32-byte AES key per remote object.
func (c *Cipher) DeriveObjectKey(objectKey string) ([]byte, error) {
	return c.deriveSubkey("davault-obj-v1:" + objectKey)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func blockAAD(objectKey string, chunkIndex int, rawSize int64) []byte {
	return []byte(fmt.Sprintf("davault:v1:%s:%d:%d", objectKey, chunkIndex, rawSize))
}

// EncryptBlock encrypts a block with a per-object HKDF key, random 12-byte nonce, and bound AAD.
func (c *Cipher) EncryptBlock(objectKey string, chunkIndex int, rawSize int64, plaintext []byte) (nonce []byte, ciphertext []byte, err error) {
	key, err := c.DeriveObjectKey(objectKey)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, fmt.Errorf("generate nonce: %w", err)
	}
	ciphertext = gcm.Seal(nil, nonce, plaintext, blockAAD(objectKey, chunkIndex, rawSize))
	return nonce, ciphertext, nil
}

// DecryptBlock decrypts and authenticates a block produced by EncryptBlock.
func (c *Cipher) DecryptBlock(objectKey string, chunkIndex int, rawSize int64, nonce []byte, ciphertext []byte) ([]byte, error) {
	key, err := c.DeriveObjectKey(objectKey)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("invalid nonce length %d", len(nonce))
	}
	plaintext, err := gcm.Open(nil, nonce, ciphertext, blockAAD(objectKey, chunkIndex, rawSize))
	if err != nil {
		return nil, fmt.Errorf("decrypt block failed (wrong key or tampered data): %w", err)
	}
	return plaintext, nil
}

// EncryptManifest compresses (Zstd) and encrypts a metadata manifest snapshot into the DVM1 format:
// Magic("DVM1", 4B) || Version(1, 2B BE) || Flags(0, 2B BE) || Salt(16B) || Nonce(12B) || Ciphertext.
func (c *Cipher) EncryptManifest(plaintext []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, fmt.Errorf("create zstd encoder: %w", err)
	}
	compressed := enc.EncodeAll(plaintext, make([]byte, 0, len(plaintext)/2))
	enc.Close()

	key, err := c.deriveSubkey(manifestKeyInfo)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate manifest nonce: %w", err)
	}

	salt := c.Salt()
	header := make([]byte, ManifestHeaderSize)
	copy(header[0:4], ManifestMagic)
	binary.BigEndian.PutUint16(header[4:6], ManifestVersion)
	binary.BigEndian.PutUint16(header[6:8], 0)
	copy(header[8:8+SaltLen], salt)
	copy(header[8+SaltLen:ManifestHeaderSize], nonce)

	return gcm.Seal(header, nonce, compressed, []byte(manifestKeyInfo)), nil
}

// DecryptManifest parses a DVM1 manifest blob, derives the exact master key using the header salt
// and caller-supplied password, authenticates/decrypts, and decompresses the JSON plaintext.
func DecryptManifest(password string, blob []byte) (salt []byte, plaintext []byte, recovered *Cipher, err error) {
	if len(blob) < ManifestHeaderSize+16 {
		return nil, nil, nil, errors.New("manifest blob too short")
	}
	if string(blob[0:4]) != ManifestMagic {
		return nil, nil, nil, fmt.Errorf("invalid manifest magic %q", string(blob[0:4]))
	}
	ver := binary.BigEndian.Uint16(blob[4:6])
	if ver != ManifestVersion {
		return nil, nil, nil, fmt.Errorf("unsupported manifest version %d", ver)
	}

	salt = make([]byte, SaltLen)
	copy(salt, blob[8:8+SaltLen])
	nonce := blob[8+SaltLen : ManifestHeaderSize]
	ct := blob[ManifestHeaderSize:]

	recovered, err = NewCipher(password, salt)
	if err != nil {
		return nil, nil, nil, err
	}
	key, err := recovered.deriveSubkey(manifestKeyInfo)
	if err != nil {
		return nil, nil, nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, nil, nil, err
	}
	compressed, err := gcm.Open(nil, nonce, ct, []byte(manifestKeyInfo))
	if err != nil {
		return nil, nil, nil, errors.New("manifest decryption failed: wrong master password or corrupted snapshot")
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create zstd decoder: %w", err)
	}
	defer dec.Close()
	plaintext, err = dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("manifest zstd decompress failed: %w", err)
	}
	return salt, plaintext, recovered, nil
}

// KeyCheckSentinel produces an encrypted sentinel string stored in system_meta to detect wrong passwords on restart.
func (c *Cipher) KeyCheckSentinel() (string, error) {
	key, err := c.deriveSubkey(sentinelKeyInfo)
	if err != nil {
		return "", err
	}
	return encryptWithKey(key, []byte(keyCheckPlaintext), []byte(sentinelKeyInfo))
}

// VerifyKeyCheck verifies a sentinel previously produced by KeyCheckSentinel.
func (c *Cipher) VerifyKeyCheck(sentinel string) error {
	key, err := c.deriveSubkey(sentinelKeyInfo)
	if err != nil {
		return err
	}
	pt, err := decryptWithKey(key, sentinel, []byte(sentinelKeyInfo))
	if err != nil {
		return errors.New("master password verification failed: wrong password or corrupted key_check")
	}
	if string(pt) != keyCheckPlaintext {
		return errors.New("master password verification failed: sentinel mismatch")
	}
	return nil
}

// EncryptSecret encrypts sensitive backend configuration JSON for storage in SQLite.
func (c *Cipher) EncryptSecret(plaintext []byte) (string, error) {
	key, err := c.deriveSubkey(secretKeyInfo)
	if err != nil {
		return "", err
	}
	return encryptWithKey(key, plaintext, []byte(secretKeyInfo))
}

// DecryptSecret decrypts a value produced by EncryptSecret.
func (c *Cipher) DecryptSecret(encoded string) ([]byte, error) {
	key, err := c.deriveSubkey(secretKeyInfo)
	if err != nil {
		return nil, err
	}
	return decryptWithKey(key, encoded, []byte(secretKeyInfo))
}

func encryptWithKey(key, plaintext, aad []byte) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	out := gcm.Seal(nonce, nonce, plaintext, aad)
	return base64.StdEncoding.EncodeToString(out), nil
}

func decryptWithKey(key []byte, encoded string, aad []byte) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns+gcm.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	return gcm.Open(nil, raw[:ns], raw[ns:], aad)
}

// CompressSmart applies Zstd compression when beneficial, skipping tiny or already-compressed files.
func CompressSmart(filename string, raw []byte) ([]byte, string, error) {
	if len(raw) < 128 {
		return raw, CompressionNone, nil
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if _, skip := incompressibleExts[ext]; skip {
		return raw, CompressionNone, nil
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, "", fmt.Errorf("create zstd encoder: %w", err)
	}
	defer enc.Close()
	compressed := enc.EncodeAll(raw, make([]byte, 0, len(raw)/2))
	if len(compressed) >= len(raw) {
		return raw, CompressionNone, nil
	}
	return compressed, CompressionZstd, nil
}

// Decompress reverses CompressSmart according to alg.
func Decompress(alg string, data []byte) ([]byte, error) {
	switch alg {
	case "", CompressionNone:
		return data, nil
	case CompressionZstd:
		dec, err := zstd.NewReader(nil)
		if err != nil {
			return nil, fmt.Errorf("create zstd decoder: %w", err)
		}
		defer dec.Close()
		out, err := dec.DecodeAll(data, nil)
		if err != nil {
			return nil, fmt.Errorf("zstd decompress: %w", err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported compression algorithm %q", alg)
	}
}
