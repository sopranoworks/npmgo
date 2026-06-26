package npmgo

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func TestVerifyIntegritySHA512(t *testing.T) {
	data := []byte("hello npmgo")
	if err := verifyIntegrity(data, sri(data)); err != nil {
		t.Errorf("valid sha512 should pass: %v", err)
	}
}

func TestVerifyIntegrityTampered(t *testing.T) {
	data := []byte("hello npmgo")
	integrity := sri(data)
	tampered := []byte("hello npmg6") // one byte changed
	if err := verifyIntegrity(tampered, integrity); err == nil {
		t.Error("tampered data must fail integrity check")
	}
}

func TestVerifyIntegritySHA256AndSHA1(t *testing.T) {
	data := []byte("payload")

	h256 := sha256.Sum256(data)
	if err := verifyIntegrity(data, "sha256-"+base64.StdEncoding.EncodeToString(h256[:])); err != nil {
		t.Errorf("sha256 should pass: %v", err)
	}

	h1 := sha1.Sum(data)
	if err := verifyIntegrity(data, "sha1-"+base64.StdEncoding.EncodeToString(h1[:])); err != nil {
		t.Errorf("sha1 should pass: %v", err)
	}
}

func TestVerifyIntegrityMultipleHashes(t *testing.T) {
	data := []byte("payload")
	h256 := sha256.Sum256(data)
	// One bogus sha1 plus a correct sha256: any matching entry is enough.
	integrity := "sha1-AAAA sha256-" + base64.StdEncoding.EncodeToString(h256[:])
	if err := verifyIntegrity(data, integrity); err != nil {
		t.Errorf("should pass when any entry matches: %v", err)
	}
}

func TestVerifyIntegrityEmpty(t *testing.T) {
	if err := verifyIntegrity([]byte("anything"), ""); err != nil {
		t.Errorf("empty integrity should pass: %v", err)
	}
}

func TestVerifyIntegrityUnsupportedAlgo(t *testing.T) {
	if err := verifyIntegrity([]byte("x"), "md5-abcd"); err == nil {
		t.Error("unsupported algorithm should fail")
	}
}
