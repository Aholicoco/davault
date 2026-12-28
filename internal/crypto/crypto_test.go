package crypto

import (
	"bytes"
	"crypto/rand"
	"strings"
	"testing"
)

func TestEncryptDecryptBlockRoundtripAndTamper(t *testing.T) {
	c, err := NewCipher("super-secret-password", nil)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	plain := []byte("hello davault zero knowledge encryption!")
	nonce, ct, err := c.EncryptBlock("packs/pack-1.dvp", 0, int64(len(plain)), plain)
	if err != nil {
		t.Fatalf("EncryptBlock: %v", err)
	}
	if bytes.Contains(ct, []byte("davault")) {
		t.Fatalf("ciphertext leaked plaintext")
	}

	got, err := c.DecryptBlock("packs/pack-1.dvp", 0, int64(len(plain)), nonce, ct)
	if err != nil {
		t.Fatalf("DecryptBlock: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("got %q, want %q", got, plain)
	}

	// Wrong object key (AAD + HKDF mismatch)
	if _, err := c.DecryptBlock("packs/pack-2.dvp", 0, int64(len(plain)), nonce, ct); err == nil {
		t.Fatalf("expected error for wrong objectKey")
	}
	// Wrong chunkIndex (AAD mismatch)
	if _, err := c.DecryptBlock("packs/pack-1.dvp", 1, int64(len(plain)), nonce, ct); err == nil {
		t.Fatalf("expected error for wrong chunkIndex")
	}
	// Wrong rawSize (AAD mismatch)
	if _, err := c.DecryptBlock("packs/pack-1.dvp", 0, int64(len(plain))+1, nonce, ct); err == nil {
		t.Fatalf("expected error for wrong rawSize")
	}
	// Wrong master password with same salt
	cWrong, err := NewCipher("wrong-password", c.Salt())
	if err != nil {
		t.Fatalf("NewCipher wrong: %v", err)
	}
	if _, err := cWrong.DecryptBlock("packs/pack-1.dvp", 0, int64(len(plain)), nonce, ct); err == nil {
		t.Fatalf("expected error for wrong password")
	}
}

func TestKeyCheckSentinelAndSecrets(t *testing.T) {
	c, err := NewCipher("my-master-key", nil)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	sentinel, err := c.KeyCheckSentinel()
	if err != nil {
		t.Fatalf("KeyCheckSentinel: %v", err)
	}
	cSame, err := NewCipher("my-master-key", c.Salt())
	if err != nil {
		t.Fatalf("NewCipher same: %v", err)
	}
	if err := cSame.VerifyKeyCheck(sentinel); err != nil {
		t.Fatalf("VerifyKeyCheck failed on right key: %v", err)
	}
	cWrong, _ := NewCipher("other-key", c.Salt())
	if err := cWrong.VerifyKeyCheck(sentinel); err == nil {
		t.Fatalf("expected VerifyKeyCheck failure on wrong key")
	}

	secret := []byte(`{"secret_access_key":"abc123"}`)
	enc, err := c.EncryptSecret(secret)
	if err != nil {
		t.Fatalf("EncryptSecret: %v", err)
	}
	dec, err := c.DecryptSecret(enc)
	if err != nil {
		t.Fatalf("DecryptSecret: %v", err)
	}
	if !bytes.Equal(dec, secret) {
		t.Fatalf("secret mismatch: got %q", dec)
	}
}

func TestCompressSmart(t *testing.T) {
	// Compressible markdown
	text := []byte(strings.Repeat("DaVault notes backup markdown content.\n", 100))
	comp, alg, err := CompressSmart("notes.md", text)
	if err != nil {
		t.Fatalf("CompressSmart text: %v", err)
	}
	if alg != CompressionZstd || len(comp) >= len(text) {
		t.Fatalf("expected zstd compression smaller than raw: alg=%s comp=%d raw=%d", alg, len(comp), len(text))
	}
	restored, err := Decompress(alg, comp)
	if err != nil {
		t.Fatalf("Decompress: %v", err)
	}
	if !bytes.Equal(restored, text) {
		t.Fatalf("decompressed mismatch")
	}

	// Incompressible extension skipped
	jpg := bytes.Repeat([]byte("A"), 2048)
	out, alg, err := CompressSmart("photo.JPG", jpg)
	if err != nil {
		t.Fatalf("CompressSmart jpg: %v", err)
	}
	if alg != CompressionNone || len(out) != len(jpg) {
		t.Fatalf("expected jpg skipped, got alg=%s", alg)
	}

	// Random bytes do not expand
	rnd := make([]byte, 2048)
	if _, err := rand.Read(rnd); err != nil {
		t.Fatalf("rand: %v", err)
	}
	out, alg, err = CompressSmart("data.bin", rnd)
	if err != nil {
		t.Fatalf("CompressSmart random: %v", err)
	}
	if alg != CompressionNone || !bytes.Equal(out, rnd) {
		t.Fatalf("expected random bytes left uncompressed, got alg=%s", alg)
	}
}

func TestManifestEncryptDecryptAndAdopt(t *testing.T) {
	orig, err := NewCipher("manifest-pass-123", nil)
	if err != nil {
		t.Fatalf("NewCipher orig: %v", err)
	}
	payload := []byte(strings.Repeat(`{"path":"/notes/a.md","sha256":"deadbeef"}`, 20))
	blob, err := orig.EncryptManifest(payload)
	if err != nil {
		t.Fatalf("EncryptManifest: %v", err)
	}
	if string(blob[:4]) != ManifestMagic {
		t.Fatalf("expected DVM1 magic, got %q", string(blob[:4]))
	}
	if bytes.Contains(blob, []byte("deadbeef")) {
		t.Fatalf("manifest leaked plaintext")
	}

	salt, got, recovered, err := DecryptManifest("manifest-pass-123", blob)
	if err != nil {
		t.Fatalf("DecryptManifest: %v", err)
	}
	if !bytes.Equal(salt, orig.Salt()) {
		t.Fatalf("salt mismatch")
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("plaintext mismatch")
	}

	// Wrong passphrase fails
	if _, _, _, err := DecryptManifest("bad-pass", blob); err == nil {
		t.Fatalf("expected error on wrong password")
	}
	// Corrupted header fails
	badMagic := bytes.Clone(blob)
	badMagic[0] = 'X'
	if _, _, _, err := DecryptManifest("manifest-pass-123", badMagic); err == nil {
		t.Fatalf("expected error on corrupted magic")
	}
	// Corrupted ciphertext tag fails
	badTag := bytes.Clone(blob)
	badTag[len(badTag)-1] ^= 0xff
	if _, _, _, err := DecryptManifest("manifest-pass-123", badTag); err == nil {
		t.Fatalf("expected error on tampered ciphertext")
	}

	// Adopt updates cipher to match orig so object blocks encrypted by orig can be decrypted.
	nonce, ct, err := orig.EncryptBlock("packs/p1.dvp", 0, 5, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := NewCipher("different-pass", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.DecryptBlock("packs/p1.dvp", 0, 5, nonce, ct); err == nil {
		t.Fatalf("expected fresh cipher with different salt/key to fail")
	}
	fresh.Adopt(recovered)
	pt, err := fresh.DecryptBlock("packs/p1.dvp", 0, 5, nonce, ct)
	if err != nil || string(pt) != "hello" {
		t.Fatalf("expected adopted cipher to decrypt block, pt=%q err=%v", pt, err)
	}
}

